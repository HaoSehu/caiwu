-- billing 域：充值记录（`/api/v1/admin/recharges`、`/api/v1/client/recharges/*`）
--
-- # 与本文件对应的 Go 实现
--
-- `cmd/adapter/billing_recharge.go` 同时实现两条读取语义：
--
--   - `BillingRechargeRepo` → 管理端列表与按单号查询（本文件前三条语句）；
--   - `PluginRechargeChannelRepo` → 渠道投影（本文件最后一条语句），
--     读 plugin 域的两张表，只做形状转换不做业务裁决。
--
-- 两者在同一个文件、同一份列集与转换规则下：同一笔充值在管理端与客户端
-- 不能出现两种状态，拆成两个文件会让这份规则复制两份。
--
-- # 为什么适配器目前不依赖 sqlc 生成物
--
-- 与 `admin_extra.sql` 同一条理由（见该文件头部）：sqlc 的产物
-- `db/gen/querier.go` 与 `db/gen/models.go` 是**全局聚合文件**，只能由协调者
-- 串行重生成（BATCH-PLAN.md「并行硬约束」）。本批次在并行窗口内提交，
-- 因此把 SQL 声明登记在这里供 `sqlc generate` 产出，而适配器侧用手写常量
-- SQL 表达同一语义——**两条路径的列集、WHERE 与参数顺序必须一致**，
-- 由 `cmd/adapter/billing_recharge_test.go` 的 sqlmock 用例逐字钉死。
--
-- # 「充值口径」的定义
--
-- 只列**充值**的支付：
--
--   - 已挂账单且 `billing_invoices.type = 'recharge'`；或
--   - 尚未挂账单（`invoice_id IS NULL`，旧库充值下单先建 payments 的直达路径）。
--
-- 这条口径来自旧库 `AdminFinanceQueryService::paginateRecharges`
-- （old_backend/app/Services/Finance/AdminFinanceQueryService.php），
-- 目的是**不让新购/续费/升级的支付额污染「本月充值额」**。
--
-- 注意 LEFT JOIN 而不是 JOIN：`invoice_id IS NULL` 的行必须保留，
-- 用 INNER JOIN 会把它们静默丢掉（充值单在挂账单之前就存在）。
--
-- # 缺表核对（2026-11-21）
--
-- 本域**不缺表**：`billing_payments` / `billing_invoices` /
-- `plugin_integration_plugins` / `plugin_integration_plugin_bindings`
-- 均已在 000010 / 000022 迁移中建好，本批次无 `needsMigration`。

-- ─────────────────────────────────────────────────────────────
-- 管理端：充值记录分页
-- ─────────────────────────────────────────────────────────────

-- name: ListAdminRecharges :many
-- 管理端充值列表（**不带状态过滤**）。
--
-- # 为什么不在这里用 sqlc.narg + sqlc.slice
--
-- MySQL 引擎的 sqlc 不支持 `sqlc.slice`（那是 Postgres 的数组语义），
-- 会退化成 Postgres 的字符串数组类型并引入 Postgres 驱动——而本项目用
-- MySQL 驱动，生成的代码无法编译。这与早前 `UTC_TIMESTAMP(3)`、
-- `LIMIT sqlc.arg(...)` 是同一类解析器能力缺口。
--
-- 因此拆成两条：不带状态过滤的（本条）与带状态过滤的（下一条）。
-- 调用方按「状态集是否为空」二选一。两条的列集、JOIN、排序必须逐字一致，
-- 否则分页与计数会漂移（有 sqlmock 用例钉住）。
SELECT p.id, p.payment_no, p.user_id, p.invoice_id, p.gateway_key, p.payment_type,
       p.plugin_name, p.option_name,
       p.amount_cents, p.currency, p.status, p.gateway_trade_no, p.paid_at,
       p.created_at
FROM billing_payments p
LEFT JOIN billing_invoices i ON i.id = p.invoice_id
WHERE (p.invoice_id IS NULL OR i.type = 'recharge')
  AND (? IS NULL OR p.gateway_key = ?)
ORDER BY p.id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminRecharges :one
-- 与 ListAdminRecharges **同一 WHERE**：否则分页元数据会与列表条数漂移。
SELECT COUNT(*)
FROM billing_payments p
LEFT JOIN billing_invoices i ON i.id = p.invoice_id
WHERE (p.invoice_id IS NULL OR i.type = 'recharge')
  AND (? IS NULL OR p.gateway_key = ?);

-- ─────────────────────────────────────────────────────────────
-- 客户端：按支付单号读单笔充值
-- ─────────────────────────────────────────────────────────────

-- name: GetRechargeByPaymentNo :one
-- 按 `payment_no`（唯一键 uk_payment_no）读单笔充值。
--
-- 归属校验**不在 SQL 里**：与 `GetByID` 同口径，本查询只回答
-- 「这个单号对应哪条支付」，由 handler 用 claims 里的用户 ID 判定归属
-- （服务层不得把 user_id 混进 WHERE 来"顺带"做鉴权：那会让
-- 「不存在」与「属于别人」在服务层就无法区分，handler 也就无法
-- 按硬规则统一成同一个 404）。
--
-- 仍然保留充值口径条件：充值端点不应能查到新购/续费订单的支付单。
SELECT p.id, p.payment_no, p.user_id, p.invoice_id, p.gateway_key, p.payment_type,
       p.plugin_name, p.option_name,
       p.amount_cents, p.currency, p.status, p.gateway_trade_no, p.paid_at,
       p.created_at
FROM billing_payments p
LEFT JOIN billing_invoices i ON i.id = p.invoice_id
WHERE p.payment_no = ?
  AND (p.invoice_id IS NULL OR i.type = 'recharge');

-- ─────────────────────────────────────────────────────────────
-- 客户端：可用充值渠道（plugin 域只读投影）
-- ─────────────────────────────────────────────────────────────

-- name: ListEnabledPaymentChannelPlugins :many
-- 已启用的支付插件（domain='payment' 且 status=1）。
--
-- 要求存在启用的 payment 绑定：没有绑定的插件等于「装了但没配」，
-- 此时展示给用户只会得到一个点了就失败的渠道（旧库
-- `PaymentGatewayManager::availableThirdPartyGateways` 也是按
-- 「网关自己报告 isEnabled()」过滤，未配置的插件直接缺席）。
--
-- 用 EXISTS 而不是 JOIN：同一插件可能有多条 payment 绑定
-- （不同 bindable 对象），JOIN 会把同一插件翻成多行、用户端渠道列表出现重复项。
--
-- 不选 `config_schema_json` / `secret_json`：渠道列表只需要标识与名称，
-- 凭据与表单 schema 不属于本端点的信息面（少一列就少一份泄露面）。
SELECT p.id, p.plugin_key, p.name
FROM plugin_integration_plugins p
WHERE p.domain = 'payment'
  AND p.status = 1
  AND EXISTS (
    SELECT 1 FROM plugin_integration_plugin_bindings b
    WHERE b.plugin_id = p.id
      AND b.status = 1
      AND b.binding_type = 'payment'
  )
ORDER BY p.id ASC;

-- ─────────────────────────────────────────────────────────────
-- 客户端：发起充值（POST /client/recharges）
-- ─────────────────────────────────────────────────────────────
--
-- # 写入顺序（三处必须一致）
--
--   1. 本文件的 `InsertUnpaidRecharge` 写一张 `type='recharge'` 的未付账单；
--   2. `billing_payments` 落一张 pending 支付单（由
--      `billing.PaymentService.CreatePayment` 完成，本文件**不重复声明**）；
--   3. 预下单失败时用 `CancelUnpaidRecharge` 作废第 1 步的账单。
--
-- 第 1、2 步**不得**放进同一事务：第三方预下单不可回滚，放进事务会出现
-- 「网关已建单、本地回滚」的对账黑洞（FIN-TX-2，与混合支付同一裁决）。
--
-- # 与旧库的差异
--
-- 旧库先把 `payments.invoice_id` 写成 NULL，到账后再补建账单
-- （`ensureRechargeInvoiceProjection`）。新实现先建未付账单再挂支付，
-- 使金额与归属在发起时就受账单级校验保护。到账链路接线时必须复用这张
-- 预建账单（按 `invoice_id` 匹配），不得补建第二张。

-- name: InsertUnpaidRecharge :execresult
-- 写一张未付充值账单。
--
-- 列集与 `cmd/adapter/billing.go` 的 `insertBillingInvoiceSQL` **必须逐字一致**：
-- 适配器复用同一条常量 SQL，本声明供 sqlc 生成同形状的查询（两条路径的
-- 列序与参数序由 `cmd/adapter/billing_recharge_test.go` 的 sqlmock 用例钉死）。
--
-- 调用方已保证：type='recharge'、status='unpaid'、payable = amount > 0、
-- requires_refund_state='none' 且 requires_refund=0（`ck_refund_state` 要求同向）。
INSERT INTO billing_invoices (
  invoice_no, user_id, order_id, origin_invoice_id, product_id,
  type, status, currency, billing_cycle, quantity,
  amount_cents, discount_cents, member_discount_cents,
  payable_cents, paid_cents, refund_cents,
  due_at, paid_at, cancelled_at,
  fulfillment_pending, requires_refund, requires_refund_state,
  created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: CancelUnpaidRecharge :execresult
-- 以 CAS 作废未收款的充值账单（预下单失败时的补偿）。
--
-- 三个条件缺一不可：
--   - `status = 'unpaid'`：已付/已取消的账单不能被这次补偿改掉；
--   - `paid_cents = 0`：并发下用户可能已经付掉，作废一笔真实收款会留下孤儿；
--   - `type = 'recharge'`：本仓储只服务充值，误传 ID 不得改到别的账单。
--
-- 返回受影响行数 0 表示状态已被并发推进——调用方必须据此判断是否需要人工核对，
-- **不得把 0 行当成功**。
UPDATE billing_invoices
SET status = 'cancelled', cancelled_at = ?, updated_at = ?
WHERE id = ? AND status = 'unpaid' AND paid_cents = 0 AND type = 'recharge';
