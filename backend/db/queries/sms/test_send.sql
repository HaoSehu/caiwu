-- 控制台测试发送的持久化（`POST /client/sms/test_sends`）。
--
-- 与 `sms_write.sql` 的分工：那个文件管签名/模板/渠道/路由的 CRUD；
-- 本文件只服务「发一条测试短信」这一个动作，它要一次写**两张表**
-- （批次 + 收件人），事务边界比 CRUD 复杂。
--
-- # 为什么批次与收件人分开写而不是一条多值 INSERT
--
-- 收件人数量可变（1..10），且每行要回填独立的发送结果（成功/失败/拦截）。
-- 合成一条语句后，回填就成了「按序号逐行更新」，反而更绕。
-- 本批用「先插批次拿 ID，再批量插收件人」，两步在同一事务内。

-- name: LoadSignatureForSend :one
-- 读一条可用于发送的签名。
--
-- **只认 approved**：未审核或已下线的签名不能用于发送——上游会拒，
-- 而在这里挡住能给出更明确的错误（「签名未通过审核」而不是「上游报错」）。
-- 平台签名（user_id=0）对所有租户可用，因此 WHERE 同时接受 user_id=0。
SELECT id, user_id, name, normalized_name, status
FROM sms_signatures
WHERE id = ?
  AND (user_id = ? OR user_id = 0)
  AND deleted_at IS NULL;

-- name: LoadTemplateForSend :one
-- 读一条可用于发送的模板。
--
-- 与签名**同口径**：只认 approved，平台模板（user_id=0）对所有租户可用。
-- **必须带 user_id 过滤**：模板 id 与签名 id 是两个独立 ID，签名处校验的
-- 归属管不到模板——不加则租户 A 可用租户 B 的 template_id 读取并使用其模板
-- 正文（跨租户越权，SMS-TESTSEND-TPL-XTENANT-02）。
SELECT id, user_id, name, content, status
FROM sms_templates
WHERE id = ?
  AND (user_id = ? OR user_id = 0)
  AND deleted_at IS NULL;

-- name: FindTestBatchByIdempotency :one
-- 幂等查询：同 (user_id, idempotency_key) 的批次。
--
-- 用于「同键重放」判断：**同键同摘要 → 返回已有批次**（幂等成功），
-- 同键不同摘要 → 409。缺这条查询就只能靠唯一键撞 1062 来发现重放，
-- 而那时已经丢失了「上次的 request_hash」这个判定依据。
SELECT id, request_hash, status
FROM sms_messages
WHERE user_id = ? AND idempotency_key = ?;

-- name: InsertTestMessageBatch :execlastid
-- 建一个测试批次。
--
-- `source` 固定 'console_test'（见迁移 000039 的列注释）。
-- 状态从 pending 起：先把「有这次发送」记下来，发送结果随后回填。
-- `billable_count` / `package_consumed` / `balance_cost_cents` 全部留 0：
-- 控制台测试发送**不计费**（这是它的用途——让用户确认签名/模板能到）。
INSERT INTO sms_messages (
    message_id, user_id, source, idempotency_key, request_hash,
    signature_id, signature_name_snapshot, template_id, template_code,
    content_rendered, total_count, status, trace_id
) VALUES (
    ?, ?, 'console_test', ?, ?,
    ?, ?, ?, ?,
    ?, ?, 'pending', ?
);

-- name: InsertTestMessageRecipient :exec
-- 写一个收件人。
--
-- `recipient` 是密文、`recipient_masked` 是脱敏值、`recipient_hash` 是 HMAC
-- （见 test_send.go 文件头）。**不得**把明文写进任何一个列。
INSERT INTO sms_message_recipients (
    batch_id, message_id, seq, recipient, recipient_masked, recipient_hash, status
) VALUES (
    ?, ?, ?, ?, ?, ?, 'pending'
);

-- name: MarkTestMessageResult :exec
-- 回填批次结果。
--
-- 上游失败时也要写（`status='failed'`）：行已在库里，静默留着 pending
-- 会让用户在列表里看到一条永远「发送中」的记录。
UPDATE sms_messages
SET status = ?,
    provider_message_id = ?,
    success_count = ?,
    failed_count = ?,
    finished_at = ?
WHERE id = ?;
