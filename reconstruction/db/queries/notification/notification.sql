-- notification 域查询：模板 / 消息流水 / 投递 Outbox / 尝试日志 / 场景配置 / 公告已读
--
-- 真源：db/migrations/000015_notification.up.sql（列名以此为准，勿臆造）
-- 语义：backend/app/Services/Messaging/MessageRepository.php:46-299
--       （record 在业务事务内落 Outbox；claim 用条件更新 + 租约；finish 只有
--        failed 且可重试才回 pending；unknown 一律终态；recoverExpired 不自动重发）
--
-- 本域约束：
--   - 8 张表**全部没有 deleted_at**（流水/投递/尝试是审计事实，模板与配置用 is_enabled 下线），
--     因此本文件不应出现 `deleted_at IS NULL`。
--   - 本域**没有金额列**，不存在小数换算。
--   - 时间一律 DATETIME(3)；队列时间一律取 **DB 时钟** CURRENT_TIMESTAMP(3)，
--     避免 worker 与 DB 时钟漂移导致「租约已过期但 worker 认为没过期」。
--   - 加密列（payload_encrypted / configuration_encrypted）只做搬运：
--     SELECT 出来的值**禁止**写日志、进队列或进错误响应（P0 R-23 解密失败 fail-fast）。
--   - 租约模型：ClaimDeliveries 只做候选扫描（不加锁），真正的领取由
--     MarkDeliveryClaimed 的条件更新裁决；0 行受影响即表示被别的 worker 抢先，调用方必须放弃该行，
--     不得重试同一行（否则会造成同一条消息被两个 worker 各发一次）。
--     因此 ClaimDeliveries + MarkDeliveryClaimed 应在**同一事务**内成对调用。

-- name: GetTemplateByKey :one
-- 发送路径按 (channel, code) 取模板正文与供应商模板号。
-- 调用方注意：必须自行判断 is_enabled；停用模板也要能让管理端读到，
-- 所以这里不过滤 is_enabled（过滤条件由调用场景决定）。
SELECT id, channel, code, name, description, audience, scene_code, subject,
       content, variables_json, provider_variables_json, provider_template_id,
       is_enabled, is_custom, sort_order, created_at, updated_at
FROM notification_notification_templates
WHERE channel = ? AND code = ?;

-- name: ListTemplatesByScene :many
-- 场景 → 模板解析：一个场景可多渠道多模板，sort_order 为同场景同渠道内的候选顺序。
-- 走 idx_scene_channel（scene_code, channel）。
-- 调用方注意：发送路径必须再用 is_enabled = 1 过滤（列已返回）；
-- 管理端审核场景绑定时需要看到停用模板，故此处不内联该过滤。
SELECT t.id, t.channel, t.code, t.name, t.audience, t.scene_code, t.subject,
       t.content, t.variables_json, t.provider_variables_json, t.provider_template_id,
       t.is_enabled, t.is_custom,
       st.sort_order
FROM notification_message_scene_templates st
JOIN notification_notification_templates t
  ON t.channel = st.channel AND t.code = st.template_code
WHERE st.audience = ? AND st.scene_code = ?
ORDER BY st.channel, st.sort_order, t.id;

-- name: InsertMessage :execresult
-- 事务 Outbox 的第一步：业务事件流水。**必须在调用方的业务事务内执行**，
-- 否则投递任务与业务状态会脱节（旧实现 record() 直接抛 LogicException）。
-- 幂等靠 uk_event_key：重复事件会返回 MySQL 1062；调用方应捕获 1062 后改用
-- GetMessageByEventKey 回读既有主键，而不是把整个业务事务判失败。
INSERT INTO notification_messages (event_key, scene, purpose, business_type, business_id)
VALUES (?, ?, ?, ?, ?);

-- name: GetMessageByEventKey :one
-- InsertMessage 撞 uk_event_key 后的回读口（重复发布同一业务事件是正常路径）。
-- 并发语义：MySQL REPEATABLE READ 下普通一致性读可能看不到刚提交的并发行；
-- 若需要在事务内确保读到最新版本，调用方应在同一事务内执行本查询，
-- 并在必要时由上层把本查询替换为加锁读（当前调用方尚无该需求，故不加 FOR UPDATE，
-- 避免把只读回读变成锁等待）。
SELECT id, event_key, scene, purpose, business_type, business_id, created_at
FROM notification_messages
WHERE event_key = ?;

-- name: GetMessageByID :one
-- 管理端/排障按主键回读事件流水（详情页、投递链路溯源）。
SELECT id, event_key, scene, purpose, business_type, business_id, created_at
FROM notification_messages
WHERE id = ?;

-- name: InsertDelivery :execresult
-- Outbox 第二步：为「接收对象 × 渠道」落一条投递任务，**与 InsertMessage 同事务**。
-- 幂等靠 uk_request_key（同一接收对象同一渠道只允许一条）：
-- 冲突返回 MySQL 1062，由调用方决定是「忽略」还是「回读既有行」——
-- 这里不用 ON DUPLICATE KEY UPDATE，是因为覆盖会重置 status/next_attempt_at，
-- 可能把已在投递中的任务打回 pending 造成重复发送。
-- status 交给列默认值 'pending'；attempts 默认 0；next_attempt_at/queue_after 由调用方
-- 传 DB 时钟（勿用进程本地时间，见文件头）。
INSERT INTO notification_message_deliveries
    (recipient_id, request_key, channel, channel_name, payload_encrypted,
     next_attempt_at, queue_after)
VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3));

-- name: ClaimDeliveries :many
-- 取待投递候选：status=pending 且到期（next_attempt_at / queue_after 都 <= DB now）。
-- 走 idx_due（status, next_attempt_at, queue_after）。
-- 调用方注意：
--   1. 本查询**不加锁**，只是候选列表；真正领取必须紧接着逐行调用 MarkDeliveryClaimed，
--      0 行受影响就丢弃该行（被别的 worker 抢走），禁止重试同一行。
--   2. 返回 payload_encrypted 是密文，只允许在本进程内解密后使用，禁止落日志/队列。
--   3. 崩溃后租约过期的行不会出现在这里（status=processing），由 ListExpiredLeases 回收。
SELECT id, recipient_id, request_key, channel, channel_name, payload_encrypted,
       attempts, next_attempt_at, queue_after
FROM notification_message_deliveries
WHERE status = 'pending'
  AND next_attempt_at <= CURRENT_TIMESTAMP(3)
  AND queue_after <= CURRENT_TIMESTAMP(3)
ORDER BY id
LIMIT ?;

-- name: MarkDeliveryClaimed :execresult
-- 领取裁决：pending → processing，写入租约令牌与截止时间。**必须与 ClaimDeliveries 同事务**。
-- lease_until 由调用方按「显著大于单次发送超时」的时长计算后传入（旧实现 300s
-- 对应 job timeout 120s：两者相等时回收会把仍在发送的任务误判终态）。
-- WHERE 里的状态与到期条件必须保留：这是防重复领取的唯一闸门。
-- 返回 0 行 = 已被他人领取，调用方立即放弃，不得重试。
UPDATE notification_message_deliveries
SET status      = 'processing',
    lease_key   = ?,
    lease_until = ?,
    error_code  = ''
WHERE id = ?
  AND status = 'pending'
  AND next_attempt_at <= CURRENT_TIMESTAMP(3)
  AND queue_after <= CURRENT_TIMESTAMP(3);

-- name: MarkDeliverySucceeded :execresult
-- 投递成功：processing → accepted / delivered（status 由调用方传入，异步网关用 accepted）。
-- 调用方注意：
--   1. WHERE 同时校验 lease_key 与租约未过期——租约已过期的 worker 必须被拒绝
--      （此时回收流程可能已把该行判为终态），0 行受影响即视为「结果丢弃」，不要重试。
--   2. attempts 在这里自增：attempts 统计的是**已完成的尝试**，
--      claim 阶段不自增，因此本次尝试序号 = 领取时读到的 attempts + 1
--      （InsertDeliveryAttempt 的 attempt_no 用同一个值）。
UPDATE notification_message_deliveries
SET status      = ?,
    error_code  = '',
    attempts    = attempts + 1,
    lease_key   = '',
    lease_until = NULL,
    updated_at  = CURRENT_TIMESTAMP(3)
WHERE id = ?
  AND status = 'processing'
  AND lease_key = ?
  AND lease_until >= CURRENT_TIMESTAMP(3);

-- name: MarkDeliveryFailed :execresult
-- 投递失败：终态 failed/unknown，或可重试时回到 pending。
-- 状态由调用方传入：
--   - 可重试（transient 且未达上限）传 'pending'，并给出指数退避后的 next_attempt_at；
--   - 不可重试或达上限传 'failed'；
--   - 传输层结果不确定（可能已产生副作用）传 'unknown'，**永不重发**。
-- CHECK 约束会拒绝非法状态，非法值直接报错而不是静默写坏状态机。
-- 重试排程一律用调用方算好的 next_attempt_at（含 30 * 2^attempts 退避，上限见旧实现），
-- queue_after 重置为 DB now，让补投队列立刻可以再次推送。
-- lease_key / 租约判断同 MarkDeliverySucceeded：过期 worker 的结果必须丢弃。
-- attempts 自增语义见 MarkDeliverySucceeded。
UPDATE notification_message_deliveries
SET status          = ?,
    error_code      = ?,
    next_attempt_at = ?,
    queue_after     = CURRENT_TIMESTAMP(3),
    attempts        = attempts + 1,
    lease_key       = '',
    lease_until     = NULL,
    updated_at      = CURRENT_TIMESTAMP(3)
WHERE id = ?
  AND status = 'processing'
  AND lease_key = ?
  AND lease_until >= CURRENT_TIMESTAMP(3);

-- name: ListExpiredLeases :many
-- 回收第一步：列出租约已过期、仍停在 processing 的行（worker 崩溃/被杀）。
-- 走 idx_due 的前缀（status），LIMIT 防止一次回收过多拖长事务。
-- 调用方注意：必须逐行调用 RecoverExpiredLease（带 status/lease_key 再校验一次），
-- 因为这些行在扫描与回收之间可能已被原 worker 正常 finish。
SELECT id, channel, attempts, lease_key, lease_until
FROM notification_message_deliveries
WHERE status = 'processing'
  AND lease_until < CURRENT_TIMESTAMP(3)
ORDER BY id
LIMIT ?;

-- name: RecoverExpiredLease :execresult
-- 回收第二步：把过期租约判为终态。**不自动重发**——发送可能已产生副作用，
-- 重发会造成重复通知；站内消息（channel = 'message'）可安全记 failed，
-- 外部渠道（email/sms 等）结果不确定，必须记 unknown。
-- 调用方注意：
--   1. 在事务内按 ListExpiredLeases 返回的 id + lease_key 逐行调用；
--      0 行受影响说明原 worker 已正常收尾，直接跳过。
--   2. attempts 自增：这次尝试确实发生过（与 MarkDeliverySucceeded/Failed 口径一致）。
--   3. 对应的 attempt 行不会自动关闭——调用方随后用
--      FinishDeliveryAttempt(attempt_no = 回收前的 attempts + 1，即本次尝试序号,
--      status = 'failed'/'unknown', error_code = 'worker_lease_expired') 收口；
--      漏掉会留下 status='processing' 的悬挂日志行（ListAttemptsByDelivery 会暴露它）。
UPDATE notification_message_deliveries
SET status      = CASE WHEN channel = 'message' THEN 'failed' ELSE 'unknown' END,
    error_code  = 'worker_lease_expired',
    attempts    = attempts + 1,
    lease_key   = '',
    lease_until = NULL,
    updated_at  = CURRENT_TIMESTAMP(3)
WHERE id = ?
  AND status = 'processing'
  AND lease_key = ?
  AND lease_until < CURRENT_TIMESTAMP(3);

-- 表选择说明：`notification_message_delivery_attempts` 的主键维度是
-- message_log_id（旧 message_logs 的逐次结果），**没有 delivery_id**；
-- 投递运行时按 delivery 收口的尝试日志在 `notification_message_delivery_attempt_logs`。
-- 因此下面三个尝试相关查询一律针对 *_attempt_logs 表。

-- name: InsertDeliveryAttempt :execresult
-- 领取时落一条尝试日志（status='processing'、finished_at 为 NULL），与 MarkDeliveryClaimed 同事务。
-- 唯一键 uk_delivery_attempt(delivery_id, attempt_no) 保证同一次尝试不会写两条：
-- attempt_no 必须用「领取时读到的 attempts + 1」，重复领取已被 MarkDeliveryClaimed 挡住，
-- 因此这里的 1062 只可能来自调用方算错 attempt_no（属于 bug，应暴露而非吞掉）。
-- duration_ms 在 FinishDeliveryAttempt 收口时回填。
INSERT INTO notification_message_delivery_attempt_logs
    (delivery_id, attempt_no, status, error_code)
VALUES (?, ?, 'processing', '');

-- name: FinishDeliveryAttempt :execresult
-- 收口一次尝试：processing → success / failed / unknown，写安全错误码、耗时与结束时间。
-- 调用方注意：
--   1. 只按 (delivery_id, attempt_no) 定位，且 WHERE status='processing' 保证幂等：
--      重复收口 0 行受影响，不会覆盖已有终态。
--   2. error_code 只能是安全编码（如 worker_lease_expired / timeout），
--      禁止写厂商响应正文；attempt_logs 表没有 error_msg 列，失败摘要不得入库。
--   3. duration_ms 由调用方测量后传入；无法测量时传 0 而不是猜。
UPDATE notification_message_delivery_attempt_logs
SET status      = ?,
    error_code  = ?,
    duration_ms = ?,
    finished_at = CURRENT_TIMESTAMP(3)
WHERE delivery_id = ?
  AND attempt_no = ?
  AND status = 'processing';

-- name: ListAttemptsByDelivery :many
-- 排障/审计：按投递任务列出全部尝试，时间正序（第一次尝试在前）。
-- 走 idx_delivery_created（delivery_id, created_at）。
-- 调用方注意：返回行可能含 processing 悬挂行（worker 崩溃且回收未收口），
-- 管理端应显式标注而不是当成成功/失败。
SELECT id, delivery_id, attempt_no, status, error_code, duration_ms, created_at, finished_at
FROM notification_message_delivery_attempt_logs
WHERE delivery_id = ?
ORDER BY attempt_no;

-- name: GetMessageConfiguration :one
-- 按「受众 + 场景」读整条场景配置（接收组与渠道策略都在密文里）。
-- 调用方注意：
--   1. configuration_encrypted 解密失败必须 fail-fast（P0 R-23），禁止回退默认配置静默发送；
--   2. 保存路径必须用 revision 做乐观锁条件更新（`WHERE revision = ?` 并 revision+1），
--      本文件暂不提供写查询；读到的 revision 只用于比对，不要回写；
--   3. 绝不把密文或解密结果写日志/队列/响应（管理员看到的应是脱敏后的组与渠道）。
SELECT id, audience, message_type, configuration_encrypted, revision, created_at, updated_at
FROM notification_message_configurations
WHERE audience = ? AND message_type = ?;


-- name: ListTemplatesByChannel :many
-- 管理端模板列表：**含停用模板**（管理端要能看到并维护全集），因此这里不过滤
-- is_enabled；需要只看启用的调用方传 narg('enabled') = 1。
-- 四个过滤条件全部可空（NULL = 不过滤），由 sqlc.narg 生成 sql.NullXxx：
-- 硬编码成「必传 channel」会让管理端无法跨渠道浏览模板。
-- 排序固定 `channel, sort_order, code, id`：
--   - 不含 ORDER BY 时 InnoDB 返回顺序不可依赖，分页会重复/漏行；
--   - `(channel, code)` 是唯一键，加 id 后排序完全确定。
-- 注意 `? IS NULL OR col = ?` 会让 idx_channel_audience_enabled 失效（全表扫），
-- 管理端每页 ≤100 行可以接受；量级上升到百万时应拆成带/不带过滤的两条查询，
-- 而不是加索引提示硬扛（与 identity.sql:ListUsers 的处理一致）。
SELECT id, channel, code, name, description, audience, scene_code, subject,
       content, variables_json, provider_variables_json, provider_template_id,
       is_enabled, is_custom, sort_order, created_at, updated_at
FROM notification_notification_templates
WHERE (sqlc.narg('channel') IS NULL OR channel = sqlc.narg('channel'))
  AND (sqlc.narg('audience') IS NULL OR audience = sqlc.narg('audience'))
  AND (sqlc.narg('scene_code') IS NULL OR scene_code = sqlc.narg('scene_code'))
  AND (sqlc.narg('enabled') IS NULL OR is_enabled = sqlc.narg('enabled'))
ORDER BY channel, sort_order, code, id
LIMIT ? OFFSET ?;

-- name: CountTemplatesByChannel :one
-- ListTemplatesByChannel 的配对数。四个过滤条件必须**逐字一致**：
-- 两边一旦漂移，分页会表现成「最后一页之后还显示有数据」。
SELECT COUNT(*)
FROM notification_notification_templates
WHERE (sqlc.narg('channel') IS NULL OR channel = sqlc.narg('channel'))
  AND (sqlc.narg('audience') IS NULL OR audience = sqlc.narg('audience'))
  AND (sqlc.narg('scene_code') IS NULL OR scene_code = sqlc.narg('scene_code'))
  AND (sqlc.narg('enabled') IS NULL OR is_enabled = sqlc.narg('enabled'));

-- name: ListDeliveries :many
-- 管理端投递记录列表（排障）：返回整行，**含 payload_encrypted**——重试路径要
-- 原样回放该密文。适配器必须把它搬进域对象，但 handler 的 DTO 绝不输出它
-- （本域红线：密文不进任何响应，见 internal/notification/http.go 文件头）。
-- status / channel 可空（NULL = 不过滤）。
-- 固定 `created_at DESC, id DESC`：排障先看最新一条；`created_at` 同毫秒时
-- 用 id 兜底，保证分页稳定（表上没有 created_at 索引，管理端每页 ≤100 行
-- 可接受全表扫；若投递表增长到百万级需另建 (status, created_at) 索引）。
SELECT id, recipient_id, request_key, channel, channel_name, payload_encrypted,
       status, attempts, next_attempt_at, queue_after,
       lease_key, lease_until, error_code, created_at, updated_at
FROM notification_message_deliveries
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('channel') IS NULL OR channel = sqlc.narg('channel'))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountDeliveries :one
-- ListDeliveries 的配对数；过滤条件必须与 ListDeliveries 逐字一致。
SELECT COUNT(*)
FROM notification_message_deliveries
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('channel') IS NULL OR channel = sqlc.narg('channel'));

-- name: ResetDeliveryToPending :execresult
-- 人工重试的唯一写入口：failed → pending。
-- **CAS 语义**：`WHERE id = ? AND status = 'failed'` 是这条语句的全部保护——
-- 只有失败终态能被拉回队列。processing（正在投递）、accepted/delivered（已送达）、
-- unknown（结果不可判定）一律 0 行，调用方据此返回「不可重试」，**不得**先查后改
-- （并发下先查后改仍会把一条刚变成 processing 的任务打回 pending，导致重复发送）。
-- 返回受影响行数：0 = 行不存在或状态不是 failed，调用方必须再读一次区分两者。
--
-- 刻意**不重置 attempts**：
--   attempt_logs 的唯一键是 (delivery_id, attempt_no)，attempt_no 直接取
--   deliveries.attempts + 1。把 attempts 清零会让下一次领取重新写 attempt_no=1，
--   撞上历史尝试行（1062），整条重试链路失效；而删除历史尝试行等于抹掉审计事实。
--   因此人工重试采用「追加一次尝试」策略：预算沿用原计数，再失败一次即回到
--   failed 终态。这也能防止一条坏收件地址被反复人工重试、持续产生渠道费用。
-- next_attempt_at / queue_after 取 DB 时钟：worker 与 DB 的时钟漂移会让
-- 「刚重置的任务」在 worker 看来仍未到期，重试要等一个退避周期才生效。
UPDATE notification_message_deliveries
SET status          = 'pending',
    error_code      = '',
    next_attempt_at = CURRENT_TIMESTAMP(3),
    queue_after     = CURRENT_TIMESTAMP(3),
    lease_key       = '',
    lease_until     = NULL,
    updated_at      = CURRENT_TIMESTAMP(3)
WHERE id = ?
  AND status = 'failed';

-- name: ListNoticeReadsByUser :many
-- 客户端的公告已读列表。**只按 user_id 定位**：user_id 必须由鉴权 claims 得出，
-- 绝不接受请求参数（否则任何登录用户都能枚举他人的阅读记录）。
-- 走 uk_user_article 的最左前缀 user_id。
-- 排序 `read_at DESC, id DESC`：客户端先看最近读的；同一毫秒用 id 兜底保证分页稳定。
SELECT id, user_id, article_id, read_at, created_at
FROM notification_notice_reads
WHERE user_id = ?
ORDER BY read_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountNoticeReadsByUser :one
-- ListNoticeReadsByUser 的配对数。
SELECT COUNT(*)
FROM notification_notice_reads
WHERE user_id = ?;

-- name: MarkNoticeRead :execresult
-- 公告已读：幂等标记。重复调用不报错、也不改动 read_at——
-- read_at 是「首次阅读时间」的审计事实，二次标记覆盖它会污染已读统计。
-- 无 deleted_at：已读是事实行，公告被软删后仍需能与主体 join（LEGACY-TABLES.md:239）。
-- 调用方注意：受影响行数 0 表示「此前已读」，据此可跳过未读数重算；
-- user_id / article_id 的跨域存在性由 identity 与 content 的接口保证，本文件不做校验（无外键）。
INSERT INTO notification_notice_reads (user_id, article_id, read_at)
VALUES (?, ?, CURRENT_TIMESTAMP(3))
ON DUPLICATE KEY UPDATE read_at = notification_notice_reads.read_at;
