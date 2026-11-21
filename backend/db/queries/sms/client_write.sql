-- sms 域：租户签名 / 模板 CRUD 的**守卫查询**（第四批）
--
-- # 为什么单独一个文件
--
-- 本批 7 个端点的核心写语句（INSERT / UPDATE / DELETE）已在
-- `db/queries/sms/sms_write.sql` 落位并生成（`db/gen/sms_write.sql.go`）。
-- 把它们搬到这里会产生**同名查询**，sqlc 直接报重复定义；而复制一份改名
-- 再存，等于让同一条 SQL 在两处独立演化——早晚漂移成「删除用 A 条件、
-- 改内容用 B 条件」。
--
-- 因此本文件只承载本批**新增**的两条读查询：它们是 7 个端点里两条硬规则
-- 的执行点，与业务写语句的关注点不同（决定「能不能写」而不是「怎么写」）。
--
-- # 两条硬规则
--
-- 1. **删除签名前必须确认没有被模板引用**（`CountSmsTemplatesBySignature`）。
--    `sms_templates.signature_id` 是 000042 新增列，没有外键；硬删签名
--    会让模板指向一个不存在的 ID，模板列表照常显示、发送时才失败——
--    错误位置离根因太远。
--
-- 2. **模板绑定的 signature_id 必须可用**（`GetSmsSignatureForTemplateBind`）。
--    归属条件写进 SQL（`user_id = ? OR is_platform = 1`），而不是先读后判：
--    服务层拿到的行**天生**已通过归属收敛，不存在「判归属的 if 被后来的
--    改动绕过」这种可能。这是本批最重要的一条——漏了就能拿别人的签名发信。

-- name: CountSmsTemplatesBySignature :one
-- 统计引用某签名的模板数（**不限租户**）。
--
-- 为什么不加 `user_id = ?`：归属校验（见下一条查询）保证了跨租户引用
-- 不该存在，但历史脏数据或直接改库可能已经造出来。此时若按租户过滤，
-- 租户删掉自己的签名会让**别人的**模板悬空——那比多返回一个 409 更糟。
-- 409 的详情只说「仍被 N 个模板引用」，不说是谁的（不泄露他人存在性）。
--
-- 参数：signature_id。
SELECT COUNT(*)
FROM sms_templates
WHERE signature_id = ?;

-- name: GetSmsSignatureForTemplateBind :one
-- 读取「模板可绑定的签名」，归属与平台豁免**写进 WHERE**。
--
-- 允许的两类：
--   - 当前租户自己的签名：`user_id = ? AND is_platform = 0`
--     （`is_platform = 0` 是防御：脏数据里可能出现 user_id 非 0 却
--     标了 is_platform 的行，那种行不该被当成租户签名）；
--   - 平台预留签名：`user_id = 0 AND is_platform = 1`
--     （表注释写明「全租户可选用」，不让绑等于这条能力无法使用）。
--
-- 无行 = 不存在 **或** 属于他人（对外同形 422，不区分）。
--
-- 只读 4 列：`status` 供服务层拒绝绑定终态 `offline`；其余列（remark /
-- provider_* / source_proof 等）与绑定判定无关，不读即不落日志、不进响应。
--
-- 参数：signature_id、user_id。
SELECT id, user_id, is_platform, status
FROM sms_signatures
WHERE id = ?
  AND ((is_platform = 1 AND user_id = 0) OR (is_platform = 0 AND user_id = ?));
