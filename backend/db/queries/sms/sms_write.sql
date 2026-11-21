-- sms 域：写路径查询（批次 B / C）
--
-- # 对应端点（api/openapi.yaml）
--
--   签名写 5 个
--     POST   /api/v1/client/sms/signatures                  clientCreateSmsSignature
--     PATCH  /api/v1/client/sms/signatures/{id}             clientUpdateSmsSignature
--     DELETE /api/v1/client/sms/signatures/{id}             clientDeleteSmsSignature
--     POST   /api/v1/client/sms/signatures/{id}/submit      clientSubmitSmsSignature
--     POST   /api/v1/client/sms/signatures/{id}/offline     clientOfflineSmsSignature
--
--   模板写 4 个
--     POST   /api/v1/client/sms/templates                   clientCreateSmsTemplate
--     PATCH  /api/v1/client/sms/templates/{id}              clientUpdateSmsTemplate
--     DELETE /api/v1/client/sms/templates/{id}              clientDeleteSmsTemplate
--     POST   /api/v1/client/sms/templates/{id}/submit       clientSubmitSmsTemplate
--
--   管理端审核 5 个
--     POST   /api/v1/admin/sms/signatures/{id}/approve      adminApproveSmsSignature
--     POST   /api/v1/admin/sms/signatures/{id}/reject       adminRejectSmsSignature
--     POST   /api/v1/admin/sms/signatures/{id}/offline      adminOfflineSmsSignature
--     POST   /api/v1/admin/sms/templates/{id}/approve       adminApproveSmsTemplate
--     POST   /api/v1/admin/sms/templates/{id}/reject        adminRejectSmsTemplate
--
--   通道 / 路由 6 个
--     POST   /api/v1/admin/sms/channels                     adminCreateSmsChannel
--     PATCH  /api/v1/admin/sms/channels/{id}                adminUpdateSmsChannel
--     DELETE /api/v1/admin/sms/channels/{id}                adminDeleteSmsChannel
--     POST   /api/v1/admin/sms/channel_routes               adminCreateSmsChannelRoute
--     PATCH  /api/v1/admin/sms/channel_routes/{id}          adminUpdateSmsChannelRoute
--     DELETE /api/v1/admin/sms/channel_routes/{id}          adminDeleteSmsChannelRoute
--
--   资源包发放 1 个
--     POST   /api/v1/admin/sms/accounts/{user_id}/package_grants  adminGrantSmsPackage
--
--   账户调整 1 个
--     PATCH  /api/v1/admin/sms/accounts/{user_id}           adminUpdateSmsAccount
--
--   设置读写 4 个（本文件的 sms_settings 部分）
--     GET    /api/v1/client/sms/settings/anti_abuse         clientGetSmsAntiAbuseSettings
--     PATCH  /api/v1/client/sms/settings/anti_abuse         clientUpdateSmsAntiAbuseSettings
--     GET    /api/v1/client/sms/settings/smart_check        clientGetSmsSmartCheckSettings
--     PATCH  /api/v1/client/sms/settings/smart_check        clientUpdateSmsSmartCheckSettings
--
--   定价写入 1 个
--     PUT    /api/v1/admin/sms/pricing                      adminUpdateSmsPricing
--
-- 适配器：`cmd/adapter/sms_write.go`（`SmsWriteRepo`）。
--
-- # 生成物的关系
--
-- 本批硬约束不允许改 `db/gen/**`、也不允许跑 `sqlc generate`（那是协调者的
-- 串行收口动作）。因此适配器使用**逐字等价的手写参数化 SQL**，先例见
-- `db/queries/sms/admin_read.sql` 与 `cmd/adapter/sms_message.go`。
-- 生成后可按 `TODO(sqlc)` 逐条替换，列集与参数顺序不变。
--
-- # 为什么 CAS 推进状态而不是「先读后写」
--
-- 签名/模板的状态迁移必须与「读到的旧状态」绑定，否则两个并发请求可以
-- 都通过前置校验、各自写一次终态（例如两次 approve）。所有 UPDATE 都带
-- `AND status = ?`（期望旧状态）+ 检查 `RowsAffected`；0 行表示被别人抢先
-- 改了，服务层翻译成 409。
--
-- # 为什么所有 client 侧 UPDATE/DELETE 都带 user_id
--
-- 越权 = 404（`signature.go` 文件头已定此规则）。把 `user_id = ?` 写进
-- WHERE，让「他人的行」与「不存在的行」在仓储层就不可区分。
-- 先 SELECT 再 UPDATE 的两段式会让「读时是你的、写时已被转走」出现窗口。
--
-- # 口径
--
-- 1. **条数是条数、金额是金额**：`sms_resource_packs.total_count` /
--    `remaining_count` / `sms_pack_transactions.delta_count` 是条；
--    `unit_price_cents` / `price_cents` 是分。本文件任何语句都不得把两者
--    相加或换算。
-- 2. **append-only**：`sms_pack_transactions` 只有 INSERT，没有 UPDATE/DELETE。
--    剩余条数的权威值在 `sms_resource_packs.remaining_count`，流水用于对账。
-- 3. 本域 13 张表均无 `deleted_at`：删除是**物理删除**，且只允许
--    draft/rejected（approved 必须先 offline）。这条由领域层把关，
--    SQL 侧只按 id+user_id+status 收敛。
-- 4. `sms_settings` 的唯一键是 `(default_scope_key, setting_key)`，其中
--    `default_scope_key = COALESCE(user_id, 0)`。写入用 ON DUPLICATE KEY
--    UPDATE，避免「读-改-写」竞态产生重复行。

-- ─────────────────────────────────────────────────────────────
-- 1. 签名读（写路径的前置读取 + 回读）
-- ─────────────────────────────────────────────────────────────
--
-- 写路径需要读取比只读端点更多的列（normalized_name / channel_type /
-- sign_type / remark / source_proof / is_default），但仍然**不读**
-- notify_email 一类 PII，也不读 provider_* 的上游密钥字段。

-- name: GetSmsSignatureForWrite :one
-- 按 id 读签名（不限租户；管理端审核与 client 写路径共用）。
-- 归属校验由调用方据返回行的 user_id 完成，或改用下面的 Owned 版本。
SELECT id, user_id, is_platform, name, normalized_name, status,
       channel_type, sign_type, remark, source_proof, reject_reason,
       provider_sign_id, provider_sign_name, provider_status,
       is_default, usage_count, submitted_at, reviewed_at, created_at
FROM sms_signatures
WHERE id = ?;

-- name: GetSmsSignatureOwnedForWrite :one
-- 会员端写路径读取：归属写进 SQL，无行 = 不存在或属于他人（统一 404）。
SELECT id, user_id, is_platform, name, normalized_name, status,
       channel_type, sign_type, remark, source_proof, reject_reason,
       provider_sign_id, provider_sign_name, provider_status,
       is_default, usage_count, submitted_at, reviewed_at, created_at
FROM sms_signatures
WHERE id = ? AND user_id = ? AND is_platform = 0;

-- name: CountSmsSignatureNameTaken :one
-- 同租户同名互斥（uk_user_name）。创建/改名前的预检。
--
-- 参数：user_id、normalized_name、exclude_id（0 = 不排除）。
-- 用 `id <> ?` 而不是 `(? = 0 OR id <> ?)`：MySQL 对同一占位符重复出现的
-- 推断在部分写法下会歧义，这里把两种情形拆成两条语句更稳。
SELECT COUNT(*)
FROM sms_signatures
WHERE user_id = ? AND normalized_name = ? AND id <> ?;

-- name: InsertSmsSignature :execresult
-- 新建签名（状态恒为 draft，由服务层决定是否立即 submit）。
--
-- 不写 provider_* 列：上游提审属于 sync/submit 端点，创建时为空。
-- `source_proof` 是 000042 新增列（资质材料），与 remark 语义不同。
INSERT INTO sms_signatures (
  user_id, is_platform, name, normalized_name, status,
  channel_type, sign_type, remark, source_proof,
  reject_reason, provider_sign_id, provider_sign_name, provider_status,
  is_default, usage_count
) VALUES (?, 0, ?, ?, 'draft', ?, ?, ?, ?, '', '', '', '', 0, 0);

-- name: UpdateSmsSignatureContent :execresult
-- 会员端改签名内容：**内容变更必须把状态重置回 pending 并清空审核记录**
-- （C-SMS-004）。这里把状态直接写成 pending（而不是 draft），因为修改
-- 后必须重新提交审核才可用，pending 与「已重新提交」是同一意图，
-- 避免「改完还是 draft，用户忘了点 submit 却以为能发」。
--
-- CAS：`status = ?` 是期望旧状态，0 行表示被并发改过 → 409。
--
-- 参数：name, normalized_name, channel_type, sign_type, remark, source_proof,
--       submitted_at, id, user_id, expected_status。
UPDATE sms_signatures
SET name = ?, normalized_name = ?, channel_type = ?, sign_type = ?,
    remark = ?, source_proof = ?,
    status = 'pending', reject_reason = '', reviewed_by = NULL,
    reviewed_at = NULL, submitted_at = ?,
    provider_sign_id = '', provider_sign_name = '', provider_status = '',
    provider_submitted_at = NULL, provider_synced_at = NULL
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- name: SubmitSmsSignature :execresult
-- 会员提交审核：draft / rejected / offline → pending。
--
-- offline 是「终态，只能新建」——但契约的 submit 响应里 409 只描述冲突；
-- 领域层对 offline 拒绝提交（见 write.go 的迁移表），SQL 侧仍按 CAS
-- 只认 draft / rejected，避免调用方绕过领域层时静默放开终态。
--
-- 参数：submitted_at, id, user_id, expected_status。
UPDATE sms_signatures
SET status = 'pending', submitted_at = ?, reject_reason = ''
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- name: OfflineSmsSignatureByClient :execresult
-- 会员下线自己的签名：approved → offline。
-- 只允许 approved（draft/pending/rejected 没有「下线」语义，
-- 它们该走删除）；CAS 的 expected 由服务层固定为 'approved'。
UPDATE sms_signatures
SET status = 'offline'
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- name: DeleteSmsSignatureOwned :execresult
-- 物理删除（库无 deleted_at）。服务层限制只允许 draft / rejected。
--
-- 参数：id, user_id, expected_status。
DELETE FROM sms_signatures
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- name: ApproveSmsSignature :execresult
-- 管理端通过：pending → approved。
--
-- `reviewed_by` 是审核员 ID（逻辑外键 → identity_admin_users.id）。
-- 参数：reviewed_by, reviewed_at, id, expected_status。
UPDATE sms_signatures
SET status = 'approved', reviewed_by = ?, reviewed_at = ?,
    reject_reason = '', provider_status = 'approved'
WHERE id = ? AND status = ?;

-- name: RejectSmsSignature :execresult
-- 管理端驳回：pending → rejected，必须带原因。
-- 参数：reject_reason, reviewed_by, reviewed_at, id, expected_status。
UPDATE sms_signatures
SET status = 'rejected', reject_reason = ?, reviewed_by = ?, reviewed_at = ?
WHERE id = ? AND status = ?;

-- name: AdminOfflineSmsSignature :execresult
-- 管理端强制下线：approved → offline（reason 进 reject_reason 作为留痕）。
-- 参数：reason, reviewed_by, reviewed_at, id, expected_status。
UPDATE sms_signatures
SET status = 'offline', reject_reason = ?, reviewed_by = ?, reviewed_at = ?
WHERE id = ? AND status = ?;

-- ─────────────────────────────────────────────────────────────
-- 2. 模板读
-- ─────────────────────────────────────────────────────────────

-- name: GetSmsTemplateForWrite :one
-- 按 id 读模板（不限租户；管理端审核用）。
-- `signature_id` 是 000042 新增列；`scene` 是 DB 词表（verify/notify/marketing）。
SELECT id, user_id, is_platform, name, scene, content, variables_json,
       remark, status, reject_reason, signature_id, created_at
FROM sms_templates
WHERE id = ?;

-- name: GetSmsTemplateOwnedForWrite :one
-- 会员端写路径读取：归属 + 非平台模板。
SELECT id, user_id, is_platform, name, scene, content, variables_json,
       remark, status, reject_reason, signature_id, created_at
FROM sms_templates
WHERE id = ? AND user_id = ? AND is_platform = 0;

-- name: InsertSmsTemplate :execresult
-- 新建模板。`status` 恒为 draft；`is_platform` 恒为 0（平台模板由迁移/运营写入）。
--
-- `variables_json` 是创建时从正文解析出的变量名列表（写入路径唯一允许
-- 重算它的地方；读路径只回已登记的值）。
INSERT INTO sms_templates (
  user_id, is_platform, name, scene, content, variables_json,
  remark, status, reject_reason, signature_id
) VALUES (?, 0, ?, ?, ?, ?, ?, 'draft', '', ?);

-- name: UpdateSmsTemplateContent :execresult
-- 会员改模板：与签名同构，内容变更重置为 pending 并清空审核记录。
--
-- 参数：name, scene, content, variables_json, remark, signature_id,
--       submitted_at, id, user_id, expected_status。
UPDATE sms_templates
SET name = ?, scene = ?, content = ?, variables_json = ?, remark = ?,
    signature_id = ?,
    status = 'pending', reject_reason = '', reviewed_by = NULL,
    reviewed_at = NULL, submitted_at = ?,
    provider_template_id = '', provider_status = '', provider_reason = '',
    provider_submitted_at = NULL, provider_synced_at = NULL
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- name: SubmitSmsTemplate :execresult
-- 会员提交模板审核：draft / rejected → pending。
-- 参数：submitted_at, id, user_id, expected_status。
UPDATE sms_templates
SET status = 'pending', submitted_at = ?, reject_reason = ''
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- name: DeleteSmsTemplateOwned :execresult
-- 物理删除（只允许 draft / rejected，由服务层把关）。
-- 参数：id, user_id, expected_status。
DELETE FROM sms_templates
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- name: ApproveSmsTemplate :execresult
-- 管理端通过：pending → approved。
-- 参数：reviewed_by, reviewed_at, id, expected_status。
UPDATE sms_templates
SET status = 'approved', reviewed_by = ?, reviewed_at = ?, reject_reason = ''
WHERE id = ? AND status = ?;

-- name: RejectSmsTemplate :execresult
-- 管理端驳回：pending → rejected。
-- 参数：reject_reason, reviewed_by, reviewed_at, id, expected_status。
UPDATE sms_templates
SET status = 'rejected', reject_reason = ?, reviewed_by = ?, reviewed_at = ?
WHERE id = ? AND status = ?;

-- ─────────────────────────────────────────────────────────────
-- 3. 通道
-- ─────────────────────────────────────────────────────────────

-- name: GetSmsChannelForWrite :one
-- 写路径读通道（含 code 冲突检测与删除前的路由引用检查所需的最小列集）。
SELECT c.id, c.code, c.name, c.provider_key, c.status, c.priority,
       c.endpoint, c.updated_at,
       EXISTS (SELECT 1 FROM platform_secrets AS ps
               WHERE ps.owner_kind = 'sms_channel' AND ps.owner_id = c.id
                 AND ps.secret_name = 'credentials') AS secrets_configured
FROM sms_channels AS c
WHERE c.id = ?;

-- name: CountSmsChannelCodeTaken :one
-- 通道编码平台内唯一（uk_code）。excludeID = 0 表示新建。
SELECT COUNT(*) FROM sms_channels WHERE code = ? AND id <> ?;

-- name: InsertSmsChannel :execresult
-- 新建通道。
--
-- **不写 credentials**：凭据属于 `platform_secrets`，而 Go 侧尚无 cw1 信封
-- 实现（见文件头）。服务层对带 credentials 的请求直接 422 拒绝，
-- 不静默忽略、也不明文落库。
--
-- `endpoint` 是 000042 新增列。`price_cents_per_segment` / `daily_cap` /
-- `weight` 不在契约的 SmsChannelInput 里，走库默认值。
--
-- 参数：code, name, provider_key, status, priority, endpoint。
INSERT INTO sms_channels (code, name, provider_key, status, priority, endpoint)
VALUES (?, ?, ?, ?, ?, ?);

-- name: UpdateSmsChannel :execresult
-- 修改通道。`status` 由契约的 `enabled` 推导（enabled=true → 1）。
--
-- 参数：code, name, provider_key, status, priority, endpoint, id。
UPDATE sms_channels
SET code = ?, name = ?, provider_key = ?, status = ?, priority = ?, endpoint = ?
WHERE id = ?;

-- name: CountSmsChannelRoutesByChannel :one
-- 删除前的引用检查：仍被路由引用的通道不可删除（契约 409）。
-- 表上虽然有 ON DELETE RESTRICT，但先查一次能给出明确的 409 而不是
-- 把 MySQL 1451 翻译成 500。
SELECT COUNT(*) FROM sms_channel_routes WHERE channel_id = ?;

-- name: DeleteSmsChannel :execresult
-- 物理删除通道（本域无软删列）。引用检查在服务层用上面的 COUNT 完成。
DELETE FROM sms_channels WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 4. 通道路由
-- ─────────────────────────────────────────────────────────────

-- name: GetSmsChannelRouteForWrite :one
-- 写路径读路由。
SELECT id, user_id, channel_id, priority, signature_id, template_id,
       category, match_type, match_value, status, created_at
FROM sms_channel_routes
WHERE id = ?;

-- name: InsertSmsChannelRoute :execresult
-- 新建路由。
--
-- `scope` 由 `user_id` 表达（NULL = global，非 NULL = tenant），迁移 000042
-- 的判定：可等价推导就不加列。
-- `match_type` / `match_value` 是历史维度：新建一律写 'all' / ''，
-- 新维度（signature_id / template_id / category）走 000042 的列。
--
-- 参数：user_id, channel_id, priority, signature_id, template_id, category, status。
INSERT INTO sms_channel_routes (
  user_id, channel_id, priority, signature_id, template_id, category,
  match_type, match_value, status
) VALUES (?, ?, ?, ?, ?, ?, 'all', '', ?);

-- name: UpdateSmsChannelRoute :execresult
-- 修改路由（同样把 match_type/match_value 归一到 'all'/''：
-- 新维度已在 000042 列上，继续保留历史维度会让两套规则互相覆盖）。
--
-- 参数：user_id, channel_id, priority, signature_id, template_id, category,
--       status, id。
UPDATE sms_channel_routes
SET user_id = ?, channel_id = ?, priority = ?, signature_id = ?,
    template_id = ?, category = ?, match_type = 'all', match_value = '',
    status = ?
WHERE id = ?;

-- name: DeleteSmsChannelRoute :execresult
DELETE FROM sms_channel_routes WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 5. 资源包发放（adminGrantSmsPackage）
-- ─────────────────────────────────────────────────────────────

-- name: GetSmsPackageSKUForGrant :one
-- 发放前锁货架行：`FOR UPDATE` 必须在事务内，保证「读有效天数」与
-- 「算 expires_at」之间没人改货架。无行 = sku 不存在 → 422。
SELECT id, code, name, count, valid_days, price_cents, status
FROM sms_package_skus
WHERE id = ?
FOR UPDATE;

-- name: InsertSmsResourcePackGrant :execresult
-- 发放资源包。
--
-- `package_no` 由服务层生成（唯一键 uk_package_no 兜底）。
-- `source` 写 'admin_grant'（库注释的合法值；契约 `SmsPackage.source`
-- 枚举是 purchase/grant/compensation，DTO 层做一次映射）。
-- `unit_price_cents` 写 0：管理端发放没有成本单价。
-- `invoice_id` 为 NULL：不产生账单。
--
-- 参数：user_id, package_no, sku_id, name_snapshot, total_count,
--       unit_price_cents(恒 0), status('active'), effective_at, expires_at, remark。
INSERT INTO sms_resource_packs (
  user_id, package_no, sku_id, invoice_id, source, name_snapshot,
  total_count, used_count, remaining_count, unit_price_cents,
  status, effective_at, expires_at, remark
) VALUES (?, ?, ?, NULL, 'admin_grant', ?, ?, 0, ?, 0, 'active', ?, ?, ?);

-- name: InsertSmsPackTransactionGrant :exec
-- 发放流水（append-only）。`delta_count` 为正、`count_after` = 发放后剩余。
--
-- 参数：pack_id, user_id, delta_count, count_after, operator_id, remark。
INSERT INTO sms_pack_transactions (
  pack_id, user_id, type, delta_count, count_after,
  message_id, operator_type, operator_id, remark
) VALUES (?, ?, 'grant', ?, ?, NULL, 'admin', ?, ?);

-- name: GetSmsResourcePackForRead :one
-- 发放后回读（供 201 响应）。
SELECT id, user_id, package_no, sku_id, name_snapshot, source,
       total_count, used_count, remaining_count, status,
       effective_at, expires_at, created_at
FROM sms_resource_packs
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 6. 账户调整（adminUpdateSmsAccount）
-- ─────────────────────────────────────────────────────────────
--
-- TODO(contract)：契约 `billing_status` 枚举 active/suspended/observation
-- 与库值 ok/insufficient 不是同一语义（model.go 的 TODO(contract)）。
-- 本批**不接受** billing_status 写入（服务层 422 拒绝并说明），
-- 只允许 payg_enabled / price_per_message_cents / reason。
--
-- `price_per_message_cents` 的落点是 `sms_pricing_rules` 的租户专属规则
-- （scope='tenant'），不是 sms_accounts 的列。写它有两条语句：
-- 先尝试更新现行租户规则，无行时插入一条新的 0 档规则。
--
-- `preferred_channel_id` **没有落库列**（coordinatorTodo 已登记）：
-- 服务层对非 null 值返回 422，不静默丢弃。

-- name: GetSmsAccountIDByUser :one
-- 账户存在性检查 + 拿主键（更新前的 CAS 前提）。
SELECT id FROM sms_accounts WHERE user_id = ?;

-- name: UpdateSmsAccountPayg :execresult
-- 调整按量开关。`status` 不在本语句里（停用/启用属另一条契约语义）。
--
-- 参数：payg_enabled, user_id, expected_payg_enabled（CAS）。
UPDATE sms_accounts
SET payg_enabled = ?
WHERE user_id = ? AND payg_enabled = ?;

-- name: UpdateTenantSmsPricingRule :execresult
-- 更新该租户现行 0 档单价规则。
--
-- 参数：unit_price_cents, user_id。
UPDATE sms_pricing_rules
SET unit_price_cents = ?
WHERE scope = 'tenant' AND user_id = ? AND min_count = 0;

-- name: InsertTenantSmsPricingRule :execresult
-- 该租户还没有 0 档规则时插入一条（ck_price_scope_user 要求 tenant 必须带 user_id）。
--
-- 参数：user_id, unit_price_cents。
INSERT INTO sms_pricing_rules (scope, user_id, min_count, unit_price_cents, currency, status)
VALUES ('tenant', ?, 0, ?, 'CNY', 1);

-- ─────────────────────────────────────────────────────────────
-- 7. 租户设置（sms_settings 两级：平台默认 + 租户覆盖）
-- ─────────────────────────────────────────────────────────────
--
-- `SmsAntiAbuseSettings` 有 5 个字段，其中 3 个在 `sms_accounts` 有列
-- （per_phone_daily_limit ← anti_abuse_phone_day_limit、
--   per_phone_min_interval_seconds ← anti_abuse_interval_seconds、
--   enabled ← anti_abuse_enabled），
-- `per_signature_hourly_limit` **无列**（000042 未补，coordinatorTodo 已登记），
-- `blocklist` 走 sms_settings 的 setting_key='blocklist'。
--
-- `SmsSmartCheckSettings` 的 `enabled` ← smart_check_enabled 列，
-- `daily_failure_rate_percent` / `daily_volume_spike_percent` 走
-- `smart_check_overrides_json`（已有列，零迁移），
-- `notify_emails` 走 sms_settings 的 setting_key='smart_check_notify_emails'
-- （`sms_accounts.notify_email` 是单值 PII 列，不用于数组）。

-- name: GetSmsAccountSettings :one
-- 读设置所需的账户列。`notify_email` **不选**：PII，且数组落点在 sms_settings。
SELECT user_id, anti_abuse_enabled, anti_abuse_interval_seconds,
       anti_abuse_phone_hour_limit, anti_abuse_phone_day_limit,
       anti_abuse_account_day_limit, smart_check_enabled,
       smart_check_overrides_json, observation_until
FROM sms_accounts
WHERE user_id = ?;

-- name: GetSmsTenantSetting :one
-- 读租户覆盖设置；无行 = 未覆盖（回落平台默认）。
SELECT setting_key, value_json
FROM sms_settings
WHERE user_id = ? AND setting_key = ?;

-- name: GetSmsEffectiveSetting :one
-- 读「租户覆盖 → 平台默认」的**单条**生效值。
--
-- 两级用 ORDER BY 表达（`user_id = ?` 的行排前面），而不是 UNION：
-- 同一 (setting_key) 至多两行（租户 1 + 平台 1），ORDER BY 后取 1 行即可，
-- 且不需要派生表（sqlc 的 MySQL 引擎解析不了外层别名）。
--
-- 参数：user_id（用于排序）, setting_key, user_id（用于过滤）。
SELECT setting_key, value_json, user_id
FROM sms_settings
WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ?
ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END
LIMIT 1;

-- name: UpsertSmsTenantSetting :exec
-- 写租户覆盖值。唯一键 `(default_scope_key, setting_key)` 保证不重复插入
-- （default_scope_key = COALESCE(user_id, 0)）。
--
-- 参数：user_id, setting_key, value_json。
INSERT INTO sms_settings (user_id, setting_key, value_json)
VALUES (?, ?, ?)
ON DUPLICATE KEY UPDATE value_json = VALUES(value_json);

-- name: UpdateSmsAntiAbuseColumns :execresult
-- 更新 sms_accounts 上能承载的三个防刷字段。
--
-- 参数：enabled, interval_seconds, phone_day_limit, user_id。
UPDATE sms_accounts
SET anti_abuse_enabled = ?,
    anti_abuse_interval_seconds = ?,
    anti_abuse_phone_day_limit = ?
WHERE user_id = ?;

-- name: UpdateSmsSmartCheckColumns :execresult
-- 更新智能检查开关与阈值覆盖 JSON。
--
-- 参数：enabled, overrides_json, user_id。
UPDATE sms_accounts
SET smart_check_enabled = ?, smart_check_overrides_json = ?
WHERE user_id = ?;

-- ─────────────────────────────────────────────────────────────
-- 8. 定价写入（adminUpdateSmsPricing）
-- ─────────────────────────────────────────────────────────────
--
-- TODO(contract)：契约 `SmsPricing.rules[]` 是按类目的单价
-- （verification/notification/marketing），而 `sms_pricing_rules` 是
-- 按 min_count 的阶梯 + 按 scope 的两级，**没有类目维度**。
--
-- 本批的处理：
--   · `default_price_cents` → 全局规则中 min_count=0 的那条（读路径同一口径）；
--   · `rules[]` → **422 拒绝**（写入会伪造类目差价，coordinatorTodo 已登记）；
--   · `observation_days` → sms_settings(user_id IS NULL, 'observation_days')。
--
-- 因此本批只实现「改全局默认单价」与「改观察期天数」。

-- name: UpdateGlobalSmsPricingRule :execresult
-- 改全局 0 档规则的单价。
-- 参数：unit_price_cents。
UPDATE sms_pricing_rules
SET unit_price_cents = ?
WHERE scope = 'global' AND user_id IS NULL AND min_count = 0;

-- name: InsertGlobalSmsPricingRule :execresult
-- 还没有全局 0 档规则时插入一条。
-- 参数：unit_price_cents。
INSERT INTO sms_pricing_rules (scope, user_id, min_count, unit_price_cents, currency, status)
VALUES ('global', NULL, 0, ?, 'CNY', 1);

-- name: UpsertSmsPlatformSetting :exec
-- 写平台默认设置（user_id IS NULL → default_scope_key = 0）。
-- 参数：setting_key, value_json。
INSERT INTO sms_settings (user_id, setting_key, value_json)
VALUES (NULL, ?, ?)
ON DUPLICATE KEY UPDATE value_json = VALUES(value_json);
