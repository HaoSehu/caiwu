-- 业务发送的读写：资源包扣减/回补、按量记账、账户与签名/模板读取。
--
-- # 为什么要这些（此前只有测试发送）
--
-- 业务发送必须**先扣条再发送**：资源包优先（用户已预付），不足走按量。
-- 此前 sms 域没有任何扣减/记账查询，因此开放 API 的发短信端点无法实现。

-- name: GetSmsAccount :one
-- 账户状态（发送前校验：active 且非欠费）。
SELECT id, user_id, status, payg_enabled, billing_status, pricing_rule_id
FROM sms_accounts
WHERE user_id = ?;

-- name: GetSmsSignatureForSend :one
-- 读取**已通过审核**的签名（含平台预留签名 is_platform=1）。
--
-- 与 `GetSmsSignatureOwned` 的区别：那条排除平台签名（会员端只该看自己的），
-- 这条允许平台签名——业务发送可以使用平台预留给全租户的签名。
SELECT id, user_id, is_platform, name, normalized_name, status
FROM sms_signatures
WHERE id = ? AND (user_id = ? OR is_platform = 1) AND status = 'approved';

-- name: GetSmsTemplateForSend :one
-- 读取已通过审核的模板（模板无平台预留，必须属于该租户）。
SELECT id, name, content
FROM sms_templates
WHERE id = ? AND user_id = ? AND status = 'approved';

-- name: FindUsableSmsPack :one
-- 找**未过期且有剩余**的资源包（FEFO：先到期的先用）。
--
-- 不看 status：`expired` / `depleted` 是派生状态，可能与 remaining/expires_at
-- 短暂不一致；以 remaining_count > 0 AND expires_at > now 为准（与
-- ListByUser 注释里的口径一致）。
SELECT id, remaining_count
FROM sms_resource_packs
WHERE user_id = ? AND remaining_count > 0 AND expires_at > ?
ORDER BY expires_at ASC, id ASC
LIMIT 1;

-- name: ConsumeSmsPack :execrows
-- 扣减资源包（CAS：剩余足够才扣）。返回 0 行 = 余量不足（并发耗尽）。
UPDATE sms_resource_packs
SET used_count = used_count + sqlc.arg('count'),
    remaining_count = remaining_count - sqlc.arg('count')
WHERE id = sqlc.arg('id') AND user_id = sqlc.arg('user_id')
  AND remaining_count >= sqlc.arg('count')
  AND expires_at > NOW(3);

-- name: RestoreSmsPack :execrows
-- 退回资源包（投递彻底失败时）。**不退回已过期/已耗尽的包**：
-- 那会让用户凭空获得一条已失效的额度。
UPDATE sms_resource_packs
SET used_count = used_count - sqlc.arg('count'),
    remaining_count = remaining_count + sqlc.arg('count')
WHERE id = sqlc.arg('id') AND user_id = sqlc.arg('user_id')
  AND expires_at > NOW(3)
  AND used_count >= sqlc.arg('count');

-- name: InsertSmsPaygCharge :execresult
-- 按量扣费记账。`uk_batch` 保证一个批次只扣一次（重试幂等）。
INSERT INTO sms_payg_charges (
  user_id, batch_id, message_id, quantity, unit_price_cents, amount_cents, status, created_at
) VALUES (?, ?, '', ?, ?, ?, 'charged', NOW(3));

-- name: MarkSmsPaygRefunded :exec
-- 把某批次的按量扣费标为已退（投递失败时）。**不删行**：保留审计。
UPDATE sms_payg_charges
SET status = 'refunded'
WHERE batch_id = ? AND user_id = ? AND status = 'charged';

-- name: MarkSmsMessageResult :exec
-- 业务发送的结果回填：状态 + 成功/失败数 + 计费条数 + 上游批次号。
--
-- 与 `MarkTestMessageResult` 的区别：那条是**控制台测试发送**专用，
-- 注释里明写「billable_count / balance_cost_cents 全部留 0」（自测不计费）。
-- 业务发送必须落计费条数，否则列表显示「计费 0 条」而实际已扣费。
UPDATE sms_messages
SET status = ?,
    provider_message_id = ?,
    success_count = ?,
    failed_count = ?,
    billable_count = ?,
    balance_cost_cents = ?,
    finished_at = NOW(3)
WHERE id = ?;

-- name: MarkSmsRecipientsAccepted :exec
-- 把某批次**前 n 个**待发收件人标为发送成功（本地计费口径）。
--
-- # 为什么按 seq 前 n 个
--
-- 上游网关只返回聚合数（accepted / rejected），不提供逐号码结果——
-- 拿不到「具体哪个号码失败」。本地能确定的只有「n 个被接受」，
-- 因此按发送顺序（seq）取前 n 个记为成功，其余记为失败。
--
-- 这是**本地计费**的明确定义，不是「送达」：真正的送达需要上游回执，
-- 当前链路没有。接口对外文案（sent 而非 delivered）与此一致。
-- MySQL 的 `UPDATE ... LIMIT` 不接受参数，改用「按 seq 取前 n 个」的子查询。
UPDATE sms_message_recipients
SET status = 'success', billable_count = 1
WHERE batch_id = sqlc.arg('batch_id')
  AND status = 'pending'
  AND seq < sqlc.arg('accepted');

-- name: MarkSmsRecipientsFailed :exec
-- 把某批次剩余的待发收件人标为发送失败（本地计费口径）。
--
-- 与上面配对使用：先标 accepted 个成功，剩下的全部失败。
-- 失败行的 billable_count 保持 0（不计费）。
UPDATE sms_message_recipients
SET status = 'failed', reason_code = 'upstream_rejected'
WHERE batch_id = ? AND status = 'pending';

-- name: MarkSmsRecipientsBlocked :exec
-- 整批被风控拦截时把所有待发收件人标为 blocked。
UPDATE sms_message_recipients
SET status = 'blocked', blocked_by = ?, reason_code = ?
WHERE batch_id = ? AND status = 'pending';

-- name: SettleSmsPaygCharge :exec
-- 按**实际接受数**结算按量扣费（本地计费口径）。
--
-- 预扣按提交数算，上游可能只接受其中一部分。这里把金额与条数改为实际值，
-- 差额即为退还部分。**只在 status='charged' 时生效**：已退款的记录不该再结算。
UPDATE sms_payg_charges
SET amount_cents = sqlc.arg('amount_cents'),
    quantity = sqlc.arg('quantity')
WHERE batch_id = sqlc.arg('batch_id') AND user_id = sqlc.arg('user_id')
  AND status = 'charged';
