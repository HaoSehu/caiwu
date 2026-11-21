-- sms 域：**上游提审网关**所需的状态读写（第五批）
--
-- # 对应端点（相对 /api/v1）
--
--   POST /client/sms/signatures/{id}/submit   clientSubmitSmsSignature   （已挂载）
--   POST /client/sms/signatures/{id}/sync     clientSyncSmsSignature     （待挂载）
--   POST /client/sms/templates/{id}/submit    clientSubmitSmsTemplate    （已挂载）
--   POST /client/sms/templates/{id}/sync      clientSyncSmsTemplate      （待挂载）
--
-- # 为什么不复用 sms_write.sql 的读写语句
--
-- `sms_write.sql` 里的 `GetSmsSignatureOwnedForWrite` / `GetSmsTemplateOwnedForWrite`
-- 是**写路径的前置读取**，列集刻意不含 `provider_status_text` /
-- `provider_reason` / `reviewed_by`（那些与「能不能改」无关）。提审与同步
-- 需要它们：
--
--   · `reviewed_by`：平台管理员人工驳回后，上游的「通过」不得覆盖人工结论
--     （否则管理员驳回一次、下次同步又把它放回可发送集合）；
--   · `provider_status_text` / `provider_reason`：同步要判断「有无变化」，
--     少了这两列就永远判成「无变化」，租户点了「刷新状态」看不到任何反馈。
--
-- 模板侧更彻底：`TemplateWriteRecord` 一个 provider_* 列都没有（000019 建表时
-- 只考虑只读），提审/同步必须自己读。
--
-- 因此本文件只登记**确实新增**的 4 条语句：两读两写（写语句按表各一条，
-- 提交与同步共用——见下）。
--
-- # 提交与同步共用一条 UPDATE
--
-- 提交要写 provider_key / provider_sign_id / provider_status / provider_status_text /
-- provider_submitted_at / provider_synced_at；同步还要写 provider_reason 并可能
-- 推进本地状态。两者若各写一条 UPDATE，就会出现「提交时漏清 reject_reason、
-- 同步时忘了 provider_submitted_at」这类只在一边成立的规则——正是两份 SQL
-- 各自演化的典型结果。
--
-- 所以每条表只有**一条** `SaveSms*ProviderState`：全部 provider_* 列无条件写
-- （值由领域层算好），条件性字段用 `COALESCE(?, 列)` / `CASE WHEN ? = 1` 表达
-- 「传 NULL/0 = 保持不变」。谁需要改什么由领域层决策（`internal/sms/provider.go`
-- 的 `decide*ProviderState`，纯函数、有迁移表测试）。
--
-- # CAS 与 RowsAffected
--
-- 所有写语句都带 `AND status = ?`（期望旧状态）+ `AND user_id = ? AND is_platform = 0`
-- （越权同形 404 的唯一执行点）。`provider_synced_at = ?` 每次都写**新时刻**，
-- 因此「真的有变化」的写入必然至少改一行；0 行 = 状态已变或资源不存在 → 409。
-- 领域层在调用前先做 `Differs*` 判定，无变化直接返回，不写库——否则 MySQL
-- 的 RowsAffected 会把「值没变」也报成 0，与「CAS 失败」不可区分。
--
-- # 列裁剪（硬约束）
--
-- 本文件的查询**逐字不出现**：`notify_email`、`credentials`、任何
-- `platform_secrets` 列、上游密钥。响应不得含完整手机号 / 完整邮箱 /
-- 渠道凭据 / 上游密钥。

-- ─────────────────────────────────────────────────────────────
-- 1. 签名提审读取（含 provider_* 与人工审核痕迹）
-- ─────────────────────────────────────────────────────────────

-- name: GetSmsSignatureProviderState :one
-- 读取提审/同步所需的签名投影。
--
-- 归属写进 WHERE：无行 = 不存在或属于他人（handler 统一 404，不区分）。
--
-- 参数：id、user_id。
SELECT id, user_id, name, normalized_name, status,
       channel_type, sign_type, remark, reject_reason,
       provider_key, provider_sign_id, provider_sign_name,
       provider_status, provider_status_text, provider_reason,
       is_default, reviewed_by, reviewed_at, submitted_at
FROM sms_signatures
WHERE id = ? AND user_id = ? AND is_platform = 0;

-- ─────────────────────────────────────────────────────────────
-- 2. 签名提审写回
-- ─────────────────────────────────────────────────────────────

-- name: SaveSmsSignatureProviderState :execresult
-- 提交 / 同步共用的写回语句。
--
-- 参数顺序（16 个）：
--
--   1  provider_key            9  status（NULL = 不改本地状态）
--   2  provider_sign_id       10  reject_reason（NULL = 不改；'' = 清空）
--   3  provider_sign_name     11  reset_is_default（1 = is_default 置 0）
--   4  provider_status        12  clear_reviewed_by（1 = reviewed_by 置 NULL）
--   5  provider_status_text   13  reviewed_at（NULL = 不改）
--   6  provider_reason        14  id
--   7  provider_submitted_at  15  user_id
--   8  provider_synced_at     16  expected_status（CAS）
--
-- `COALESCE(?, 列)` 是「NULL 表示保持不变」的唯一写法：MySQL 的
-- `CASE WHEN ? IS NULL` 在部分驱动下参数类型推断不稳，而 COALESCE 对
-- sql.NullString / sql.NullTime 都按原生 NULL 处理。
UPDATE sms_signatures
SET provider_key = ?,
    provider_sign_id = ?,
    provider_sign_name = ?,
    provider_status = ?,
    provider_status_text = ?,
    provider_reason = ?,
    provider_submitted_at = COALESCE(?, provider_submitted_at),
    provider_synced_at = ?,
    status = COALESCE(?, status),
    reject_reason = COALESCE(?, reject_reason),
    is_default = CASE WHEN ? = 1 THEN 0 ELSE is_default END,
    reviewed_by = CASE WHEN ? = 1 THEN NULL ELSE reviewed_by END,
    reviewed_at = COALESCE(?, reviewed_at)
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;

-- ─────────────────────────────────────────────────────────────
-- 3. 模板提审读取
-- ─────────────────────────────────────────────────────────────

-- name: GetSmsTemplateProviderState :one
-- 读取提审/同步所需的模板投影。
--
-- 参数：id、user_id。
SELECT id, user_id, name, scene, content, remark, status, reject_reason,
       provider_key, provider_template_id, provider_status,
       provider_status_text, provider_reason, reviewed_by, reviewed_at
FROM sms_templates
WHERE id = ? AND user_id = ? AND is_platform = 0;

-- ─────────────────────────────────────────────────────────────
-- 4. 模板提审写回
-- ─────────────────────────────────────────────────────────────

-- name: SaveSmsTemplateProviderState :execresult
-- 提交 / 同步共用的写回语句（与签名同构，去掉 is_default —— 模板表无该列）。
--
-- 参数顺序（14 个）：
--
--   1  provider_key                6  provider_submitted_at（NULL = 不改）
--   2  provider_template_id        7  provider_synced_at
--   3  provider_status             8  status（NULL = 不改）
--   4  provider_status_text        9  reject_reason（NULL = 不改；'' = 清空）
--   5  provider_reason            10  clear_reviewed_by（1 = reviewed_by 置 NULL）
--                                 11  reviewed_at（NULL = 不改）
--                                 12  id
--                                 13  user_id
--                                 14  expected_status（CAS）
--
-- 注意：模板表**没有** `provider_sign_name` 这类冗余列，模板名本身就是
-- 上游展示名，故 `provider_template_id` 之后直接是 `provider_status`。
UPDATE sms_templates
SET provider_key = ?,
    provider_template_id = ?,
    provider_status = ?,
    provider_status_text = ?,
    provider_reason = ?,
    provider_submitted_at = COALESCE(?, provider_submitted_at),
    provider_synced_at = ?,
    status = COALESCE(?, status),
    reject_reason = COALESCE(?, reject_reason),
    reviewed_by = CASE WHEN ? = 1 THEN NULL ELSE reviewed_by END,
    reviewed_at = COALESCE(?, reviewed_at)
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?;
