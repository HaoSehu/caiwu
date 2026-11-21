-- 营销与场景配置的查询（`notification.SceneStore` / `CouponCampaignStore` /
-- `AmbassadorStore` / `ReceiptStore` 的 SQL 真源）。
--
-- 适配器 `cmd/adapter/notification_marketing.go` 用**逐字等价**的参数化手写 SQL
-- 实现同一批语句（本批禁止改 `db/gen/**`，`sqlc generate` 由协调者统一跑）。
-- 因此两处必须保持同步：本文件是**语义真源**，改这里就必须改适配器。
--
-- 表归属（三张表分属三个迁移文件，但都是本子域的存储）：
--   notification_message_configurations   000015 通知
--   notification_message_scene_templates  000015 通知
--   billing_coupon_campaigns             000010 计费
--   marketing_promotion_ambassadors      000020 营销
--
-- 跨域只读投影（**只读不写**）：
--   billing_coupons.id / discount_*      创建活动时复制面额
--   identity_users.promotion_ambassador_id / 脱敏摘要列  大使档位的指派关系

-- ─────────────────────────────────────────────────────────────
-- 消息场景
-- ─────────────────────────────────────────────────────────────
--
-- 库里**没有场景表**（见 internal/notification/marketing.go 文件头错配 1）：
-- 场景全集 = 配置行的 (audience, message_type) ∪ 关联行的 (audience, scene_code)。
-- 用 INNER JOIN 会丢掉「只配了模板、尚未建配置」的场景（旧库确实存在）。
--
-- GROUP_CONCAT 忽略 NULL，因此配置分支贡献的 NULL channel 不会污染渠道集合。
-- 排序固定 `audience, scene_code`：无 ORDER BY 时 InnoDB 顺序不可依赖，分页会漏行。

-- name: ListMessageScenes :many
SELECT audience, scene_code,
       MAX(CASE WHEN has_config = 1 THEN updated_at END) AS config_updated_at,
       MAX(has_config) AS has_config,
       MAX(updated_at) AS updated_at,
       GROUP_CONCAT(channel ORDER BY channel SEPARATOR ',') AS channels
FROM (
  SELECT audience AS audience, message_type AS scene_code, updated_at AS updated_at,
         1 AS has_config, NULL AS channel
  FROM notification_message_configurations
  UNION ALL
  SELECT audience, scene_code, updated_at, 0, channel
  FROM notification_message_scene_templates
) u
GROUP BY audience, scene_code
ORDER BY audience, scene_code
LIMIT ? OFFSET ?;

-- name: CountMessageScenes :one
-- ListMessageScenes 的配对数。用 UNION（去重）而不是 UNION ALL + COUNT(DISTINCT)：
-- 两分支的「场景身份」就是 (audience, scene_code)，去重语义与 GROUP BY 完全一致。
SELECT COUNT(*) FROM (
  SELECT audience, message_type AS scene_code FROM notification_message_configurations
  UNION
  SELECT audience, scene_code FROM notification_message_scene_templates
) u;

-- name: InsertMessageSceneConfiguration :exec
-- 新建场景配置（revision 从 1 起，与 ck_ntf_config_revision CHECK (revision >= 1) 一致）。
-- configuration_encrypted 是整条配置的密文：调用方（域层）负责加密，
-- 本语句只搬运，**不得**在此拼接或记录明文（P0 R-23）。
-- 唯一键 uk_audience_type 冲突（1062）由适配器翻译成 ErrSceneExists（409）。
INSERT INTO notification_message_configurations
  (audience, message_type, configuration_encrypted, revision, created_at, updated_at)
VALUES (?, ?, ?, 1, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3));

-- ─────────────────────────────────────────────────────────────
-- 发券活动
-- ─────────────────────────────────────────────────────────────
--
-- 派生列（放在最后，与适配器 scanCouponCampaign 的扫描顺序一致）：
--   last_coupon_template_id  从该活动已生成的券反推「活动要发哪一种券」
--                            （活动表没有 coupon_id 列，见域层文件头错配 3）
--   dispatched_total         已生成券张数
-- 两个子查询都过滤 deleted_at：软删的券不属于「发过」的券，计入会让统计虚高。

-- name: ListCouponCampaigns :many
-- 排序固定 `sort_order DESC, id DESC`（旧系统 adminList 口径）：新配的活动在前，
-- 同 sort_order 用 id 兜底保证分页稳定。
SELECT c.id, c.name, c.weekdays, c.trigger_time, c.status,
       c.last_dispatched_at, c.created_at,
       COALESCE((SELECT cp.id FROM billing_coupons cp
                  WHERE cp.coupon_campaign_id = c.id AND cp.deleted_at IS NULL
                  ORDER BY cp.id DESC LIMIT 1), 0) AS last_coupon_template_id,
       (SELECT COUNT(*) FROM billing_coupons cp2
         WHERE cp2.coupon_campaign_id = c.id AND cp2.deleted_at IS NULL) AS dispatched_total
FROM billing_coupon_campaigns c
ORDER BY c.sort_order DESC, c.id DESC
LIMIT ? OFFSET ?;

-- name: CountCouponCampaigns :one
SELECT COUNT(*) FROM billing_coupon_campaigns;

-- name: GetCouponCampaign :one
-- 按主键读一行（创建后回读）。列清单必须与 ListCouponCampaigns 逐字一致。
SELECT c.id, c.name, c.weekdays, c.trigger_time, c.status,
       c.last_dispatched_at, c.created_at,
       COALESCE((SELECT cp.id FROM billing_coupons cp
                  WHERE cp.coupon_campaign_id = c.id AND cp.deleted_at IS NULL
                  ORDER BY cp.id DESC LIMIT 1), 0) AS last_coupon_template_id,
       (SELECT COUNT(*) FROM billing_coupons cp2
         WHERE cp2.coupon_campaign_id = c.id AND cp2.deleted_at IS NULL) AS dispatched_total
FROM billing_coupon_campaigns c
WHERE c.id = ?;

-- name: InsertCouponCampaign :execresult
-- 从券模板复制面额与适用范围，创建活动。
--
-- 为什么是一条 INSERT ... SELECT：活动表的 discount_scope / discount_type /
-- discount_value_cents 都是 NOT NULL 且带 CHECK 约束（000010 迁移），而契约的
-- CouponCampaignInput 只有 name/coupon_id/weekdays/trigger_time/audience/enabled
-- ——面额必须来自被引用的券模板。把「券模板存在性」与「复制」合成一条语句，
-- 避免「先查后插」在并发下漏掉「查完就被软删」的券模板；
-- RowsAffected = 0 精确表示「券模板不存在或已软删」。
--
-- weekdays 以 JSON 字面量参数写入：MySQL 接受字符串到 JSON 列的隐式转换，
-- 非法 JSON 会以 3140 在插入期失败（比写入一段坏 JSON 更早暴露）。
-- 刻意不写 description：活动描述留空，旧系统的描述由运营另填（本批契约无该字段）。
INSERT INTO billing_coupon_campaigns
  (name, description, weekdays, trigger_time, issue_quantity, valid_duration_hours,
   discount_scope, discount_type, discount_value_cents, discount_percent_bp,
   min_amount_cents, max_discount_amount_cents, billing_cycles, product_ids,
   requires_product_ids, first_order_only, only_old_client, is_discount,
   per_user_limit, status, sort_order, created_at, updated_at)
SELECT ?, cp.description, CAST(? AS JSON), ?, 1, NULL,
       cp.discount_scope, cp.discount_type, cp.discount_value_cents, cp.discount_percent_bp,
       cp.min_amount_cents, cp.max_discount_amount_cents, cp.billing_cycles, cp.product_ids,
       cp.requires_product_ids, cp.first_order_only, cp.only_old_client, cp.is_discount,
       cp.per_user_limit, ?, 0, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3)
FROM billing_coupons cp
WHERE cp.id = ? AND cp.deleted_at IS NULL;

-- ─────────────────────────────────────────────────────────────
-- 推广大使
-- ─────────────────────────────────────────────────────────────
--
-- 指派关系（会员 → 档位）存在 identity 域：identity_users.promotion_ambassador_id。
-- 本域只读，**不写**（写权属于身份域批次）。
--
-- `u.id = (SELECT MIN(...))` 而不是直接 JOIN 条件：同一档位若被多名会员共享，
-- 直接 JOIN 会让一个档位在列表里重复出现（分页 total 与实际行数不符）。
-- 只取脱敏列 phone_masked，**不取 phone**（多查一列就多一个泄露面）。

-- name: ListPromotionAmbassadors :many
SELECT a.id, a.name, a.reward_rate_bp, a.renewal_reward_rate_bp,
       a.status, a.remark, a.created_at, a.updated_at,
       u.id, u.account, u.display_name, u.phone_masked, u.customer_type
FROM marketing_promotion_ambassadors AS a
LEFT JOIN identity_users AS u ON u.id = (
  SELECT MIN(u2.id) FROM identity_users u2
   WHERE u2.promotion_ambassador_id = a.id AND u2.deleted_at IS NULL
)
ORDER BY a.id
LIMIT ? OFFSET ?;

-- name: CountPromotionAmbassadors :one
SELECT COUNT(*) FROM marketing_promotion_ambassadors;

-- name: GetPromotionAmbassador :one
-- 按主键读一行（创建后回读）。列清单必须与 ListPromotionAmbassadors 逐字一致。
SELECT a.id, a.name, a.reward_rate_bp, a.renewal_reward_rate_bp,
       a.status, a.remark, a.created_at, a.updated_at,
       u.id, u.account, u.display_name, u.phone_masked, u.customer_type
FROM marketing_promotion_ambassadors AS a
LEFT JOIN identity_users AS u ON u.id = (
  SELECT MIN(u2.id) FROM identity_users u2
   WHERE u2.promotion_ambassador_id = a.id AND u2.deleted_at IS NULL
)
WHERE a.id = ?;

-- name: GetAmbassadorUser :one
-- 创建档位时的会员存在性校验与名称来源（只查脱敏列）。
SELECT id, account, display_name, phone_masked, customer_type
FROM identity_users
WHERE id = ? AND deleted_at IS NULL;

-- name: CountAmbassadorName :one
-- 名称判重。库里**没有**名称唯一键（旧系统靠应用层判重），
-- 因此这是「尽力而为」的检查：并发下两个同名请求可能双双通过。
-- 加强需加唯一索引（迁移，本批禁改）——见 coordinatorTodo。
SELECT COUNT(*) FROM marketing_promotion_ambassadors WHERE name = ?;

-- name: InsertPromotionAmbassador :execresult
-- 契约只有一个 rebate_bp，而表里分新购/续费两个比率：本实现把两者写成**同值**
-- （契约未区分）。旧系统这两个比率独立可配；若产品要求恢复区分，需在契约里加字段，
-- 本批不擅自编造第二个值。
INSERT INTO marketing_promotion_ambassadors
  (name, reward_rate_bp, renewal_reward_rate_bp, status, remark, created_at, updated_at)
VALUES (?, ?, ?, 1, NULL, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3));

-- ─────────────────────────────────────────────────────────────
-- 渠道回执
-- ─────────────────────────────────────────────────────────────
--
-- 归属经**接收人行**判定：notification_message_recipients 的
-- (audience='customer', account_id=?) 。不按 deliveries.recipient_id 直接比用户 ID
-- —— recipient_id 是接收人行主键，与用户 ID 不在同一命名空间。
--
-- 幂等与「不倒退」全部写进 UPDATE 的 WHERE（CAS），不做「先读后判断」：
-- 并发下先读后改会基于过时快照决策，让迟到的失败回执推翻一条已送达的任务。

-- name: GetOwnedDeliveryStatus :one
-- 定位「该投递 + 该归属用户」并取当前状态。命中 0 行 → ErrDeliveryNotFound（404 同形）。
SELECT d.status
FROM notification_message_deliveries d
JOIN notification_message_recipients r ON r.id = d.recipient_id
WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?;

-- name: MarkDeliveryDelivered :execresult
-- delivered 是**可覆盖其它状态**的更强事实（渠道确认送达能修正我们侧超时误判的
-- failed/unknown），但重复上报不重复写（status <> 'delivered'）。
-- 清空租约字段：任务已落定，残留租约会让 worker 的回收扫描把它当成「可回收」。
--
-- **归属条件必须在这条 UPDATE 里**：回执端点由任意一把开放 API 密钥调用，
-- 只按 id 更新等于让任何密钥改他人的投递状态（越权写）。写成 UPDATE ... JOIN
-- 而不是「前置 SELECT 校验 + 裸 UPDATE」：后者在两条语句之间留了窗口，
-- 且一旦有人去掉前置读，写路径就完全失去归属保护。
--
-- 占位符顺序：d.id, r.account_id。
UPDATE notification_message_deliveries d
JOIN notification_message_recipients r ON r.id = d.recipient_id
SET d.status = 'delivered',
    d.error_code = '',
    d.lease_key = '',
    d.lease_until = NULL,
    d.updated_at = CURRENT_TIMESTAMP(3)
WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?
  AND d.status <> 'delivered';

-- name: MarkDeliveryFailedByReceipt :execresult
-- 失败回执只允许从**非终态**（pending / processing / accepted）迁入：
--   · 已 delivered 的任务不能被迟到的失败回执推翻（那会让「其实收到了」变成「没收到」）；
--   · unknown 是「不可判定」终态，失败回执不能把它变成确定失败（会误导人工重试）。
-- 两种情况下 0 行都表示「已忽略」，调用方据此返回 204（外部系统的尽力回执
-- 报错只会让它无限重试同一批无效回执）。
--
-- error_code 写固定安全码（provider_reported_failure），不写渠道原文：
-- 该列语义是「不含厂商响应正文的安全编码」，且会进排障列表与告警聚合。
--
-- 归属条件与 delivered 同理写进 UPDATE。占位符顺序：error_code, d.id, r.account_id。
UPDATE notification_message_deliveries d
JOIN notification_message_recipients r ON r.id = d.recipient_id
SET d.status = 'failed',
    d.error_code = ?,
    d.lease_key = '',
    d.lease_until = NULL,
    d.updated_at = CURRENT_TIMESTAMP(3)
WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?
  AND d.status IN ('pending', 'processing', 'accepted');
