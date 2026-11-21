-- billing 域：管理端订单 / 账单查询与冲正（`/api/v1/admin/billing/*`）
--
-- # 与本文件对应的 Go 实现
--
-- `cmd/adapter/billing_admin_extra.go`（`BillingAdminExtraRepo` /
-- `BillingAdminInvoiceExtraRepo`）实现本文件登记的全部读取语义。
--
-- # 为什么这里有「动态筛选」的说明而不是一条条固定查询
--
-- 管理端列表的筛选是**组合式**的：status × type × user_id × q ×
-- requires_refund_state × created_from/to。sqlc 只能表达固定 WHERE，
-- 组合式筛选若逐组合生成会组合爆炸。因此：
--
--   - 下面每条查询都带 `sqlc.narg(...)` 条件（`(:param IS NULL OR col = :param)`），
--     sqlc 会为它生成**一份带全部可选参数的函数**，由 MySQL 自行裁剪谓词；
--   - 适配器侧为了复用同一份 WHERE 片段构造器（测试可断言），
--     用参数化拼接实现等价语义（片段是常量，值全部走 `?`）。
--     两条路径的**列集与参数顺序必须一致**——由
--     `cmd/adapter/billing_admin_extra_test.go` 的 sqlmock 用例钉死。
--
-- # 需要协调者执行的生成
--
-- 本文件新增 13 条查询，`sqlc generate` 后应在 `db/gen/` 产出（前 8 条对应查询侧，后面是写路径与跨域投影）：
--
--   ListAdminOrders           → ListAdminOrdersParams / ListAdminOrdersRow
--   CountAdminOrders          → CountAdminOrdersParams
--   GetAdminOrder             → GetAdminOrderRow            （新增，与 GetOrderByID 列集不同）
--   ListAdminInvoices         → ListAdminInvoicesParams / ListAdminInvoicesRow
--   CountAdminInvoices        → CountAdminInvoicesParams
--   GetAdminInvoice           → GetAdminInvoiceRow          （新增，多 service_id / requires_refund_note）
--   ListInvoiceRefunds        → ListInvoiceRefundsRow       （读 finance_refunds）
--   ListProvisionAttemptsForServices → ListProvisionAttemptsForServicesRow
--
-- 适配器当前**不依赖**这些生成物（它走参数化拼接，见上）。生成后可按需
-- 迁移到生成函数，但**不是本批次的必要条件**：契约要求的是端点可用。
--
-- 注意：`db/gen/querier.go` 与 `db/gen/models.go` 是全局聚合文件，
-- 只能由协调者串行重生成（见 BATCH-PLAN.md「并行硬约束」）。

-- ─────────────────────────────────────────────────────────────
-- 订单
-- ─────────────────────────────────────────────────────────────

-- name: GetAdminOrder :one
-- 管理端订单详情。列集与 ListAdminOrders 共用（列表/详情不得分叉）。
SELECT o.id, o.order_no, o.user_id, o.product_id, o.type, o.status, o.currency,
       o.amount_cents, o.discount_cents, o.member_discount_cents,
       o.paid_cents, o.refund_cents, o.billing_cycle, o.quantity,
       o.product_snapshot,
       o.service_id, o.paid_at, o.refunded_at, o.cancelled_at, o.created_at,
       o.remark
FROM billing_orders o
WHERE o.id = ?;

-- name: ListAdminOrders :many
-- 管理端订单列表。
--
-- `q` 按订单号或**会员账号**模糊搜：账号在 identity_users，
-- 用子查询而非 JOIN，避免同一用户多行时把订单结果翻倍。
-- 转义由调用方完成（`!` 作转义符，LIKE 后跟 ESCAPE '!'）。
SELECT o.id, o.order_no, o.user_id, o.product_id, o.type, o.status, o.currency,
       o.amount_cents, o.discount_cents, o.member_discount_cents,
       o.paid_cents, o.refund_cents, o.billing_cycle, o.quantity,
       o.product_snapshot,
       o.service_id, o.paid_at, o.refunded_at, o.cancelled_at, o.created_at,
       o.remark
FROM billing_orders o
WHERE (sqlc.narg('status') IS NULL OR o.status = sqlc.narg('status'))
  AND (sqlc.narg('type') IS NULL OR o.type = sqlc.narg('type'))
  AND (sqlc.narg('user_id') IS NULL OR o.user_id = sqlc.narg('user_id'))
  AND (sqlc.narg('q') IS NULL
       OR o.order_no LIKE sqlc.narg('q')
       OR o.user_id IN (SELECT id FROM identity_users WHERE account LIKE sqlc.narg('q')))
  AND (sqlc.narg('created_from') IS NULL OR o.created_at >= sqlc.narg('created_from'))
  AND (sqlc.narg('created_to') IS NULL OR o.created_at <= sqlc.narg('created_to'))
ORDER BY o.id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminOrders :one
SELECT COUNT(*)
FROM billing_orders o
WHERE (sqlc.narg('status') IS NULL OR o.status = sqlc.narg('status'))
  AND (sqlc.narg('type') IS NULL OR o.type = sqlc.narg('type'))
  AND (sqlc.narg('user_id') IS NULL OR o.user_id = sqlc.narg('user_id'))
  AND (sqlc.narg('q') IS NULL
       OR o.order_no LIKE sqlc.narg('q')
       OR o.user_id IN (SELECT id FROM identity_users WHERE account LIKE sqlc.narg('q')))
  AND (sqlc.narg('created_from') IS NULL OR o.created_at >= sqlc.narg('created_from'))
  AND (sqlc.narg('created_to') IS NULL OR o.created_at <= sqlc.narg('created_to'));

-- ─────────────────────────────────────────────────────────────
-- 账单
-- ─────────────────────────────────────────────────────────────

-- name: GetAdminInvoice :one
-- 管理端账单详情。比 GetInvoiceByID 多 service_id 与 requires_refund_note：
-- 前者用于推导开通状态、把红字账单挂回实例账单页签；
-- 后者是运营认领/冲抵/清除时写下的处理依据。
SELECT i.id, i.invoice_no, i.user_id, i.order_id, i.origin_invoice_id, i.product_id,
       i.type, i.status, i.currency, i.billing_cycle, i.quantity,
       i.amount_cents, i.discount_cents, i.member_discount_cents,
       i.payable_cents, i.paid_cents, i.refund_cents,
       i.due_at, i.paid_at, i.cancelled_at,
       i.fulfillment_pending, i.requires_refund, i.requires_refund_state,
       i.created_at, i.updated_at,
       i.service_id, i.requires_refund_note
FROM billing_invoices i
WHERE i.id = ?;

-- name: ListAdminInvoices :many
-- 管理端账单列表。
--
-- `requires_refund_state` 按**状态机**筛，不按布尔 flag 筛：
-- flag 置 1 后永不复位（审计痕迹），按它筛会把已处理完的单调出来。
SELECT i.id, i.invoice_no, i.user_id, i.order_id, i.origin_invoice_id, i.product_id,
       i.type, i.status, i.currency, i.billing_cycle, i.quantity,
       i.amount_cents, i.discount_cents, i.member_discount_cents,
       i.payable_cents, i.paid_cents, i.refund_cents,
       i.due_at, i.paid_at, i.cancelled_at,
       i.fulfillment_pending, i.requires_refund, i.requires_refund_state,
       i.created_at, i.updated_at,
       i.service_id, i.requires_refund_note
FROM billing_invoices i
WHERE (sqlc.narg('status') IS NULL OR i.status = sqlc.narg('status'))
  AND (sqlc.narg('type') IS NULL OR i.type = sqlc.narg('type'))
  AND (sqlc.narg('user_id') IS NULL OR i.user_id = sqlc.narg('user_id'))
  AND (sqlc.narg('requires_refund_state') IS NULL
       OR i.requires_refund_state = sqlc.narg('requires_refund_state'))
  AND (sqlc.narg('q') IS NULL
       OR i.invoice_no LIKE sqlc.narg('q')
       OR i.user_id IN (SELECT id FROM identity_users WHERE account LIKE sqlc.narg('q')))
ORDER BY i.id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminInvoices :one
SELECT COUNT(*)
FROM billing_invoices i
WHERE (sqlc.narg('status') IS NULL OR i.status = sqlc.narg('status'))
  AND (sqlc.narg('type') IS NULL OR i.type = sqlc.narg('type'))
  AND (sqlc.narg('user_id') IS NULL OR i.user_id = sqlc.narg('user_id'))
  AND (sqlc.narg('requires_refund_state') IS NULL
       OR i.requires_refund_state = sqlc.narg('requires_refund_state'))
  AND (sqlc.narg('q') IS NULL
       OR i.invoice_no LIKE sqlc.narg('q')
       OR i.user_id IN (SELECT id FROM identity_users WHERE account LIKE sqlc.narg('q')));

-- name: ListInvoiceRefunds :many
-- 账单下的退款单（只读投影 finance_refunds）。
-- **不按 status 过滤**：详情页要让运营看到失败的退款尝试。
SELECT id, invoice_id, amount_cents, status, reason, created_at
FROM finance_refunds
WHERE invoice_id = ?
ORDER BY id DESC;

-- ─────────────────────────────────────────────────────────────
-- 红字冲正（写）
-- ─────────────────────────────────────────────────────────────

-- name: LockInvoiceForReversal :one
-- 冲正前锁原单。**必须在事务内调用**：FOR UPDATE 的行锁在自动提交下
-- 语句结束即释放，「复查 → 写入」之间会出现并发窗口。
SELECT id, invoice_no, user_id, service_id, product_id, status, type, currency,
       amount_cents, paid_cents, billing_cycle
FROM billing_invoices
WHERE id = ?
FOR UPDATE;

-- name: FindRedLetterByOrigin :one
-- 查同原单的有效红字。存在即冲突（同原单至多一张红字）。
SELECT id, invoice_no
FROM billing_invoices
WHERE origin_invoice_id = ? AND type = 'refund'
LIMIT 1;

-- name: InsertRedLetterInvoice :execresult
-- 写入负数红字账单。
--
-- 继承原单的 service_id（实例账单页签按它过滤），**不继承 order_id**
-- （红字单是独立冲抵凭证，挂回原订单会让对账把它当成该订单的第二张账单）。
--
-- `requires_refund_state='none'` 与 `requires_refund=0` 必须同向：
-- `ck_refund_state` 要求 none ⇔ flag=0。
INSERT INTO billing_invoices (
  invoice_no, user_id, origin_invoice_id, service_id, product_id,
  type, status, currency, billing_cycle,
  amount_cents, discount_cents, member_discount_cents, payable_cents, paid_cents,
  config_snapshot, paid_at, remark,
  requires_refund, requires_refund_state, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ClearInvoiceRefundRequirement :execrows
-- 以 CAS 把 requires_refund_state 推进到 cleared。
--
-- **必须在事务内、且紧跟在 LockInvoiceRefundState 之后调用**：
-- 服务层先用 `LockInvoiceRefundState` 行锁重读并复核前置状态，
-- 再执行本语句；两步同事务保证「复核 → 写」之间没有并发窗口。
--
-- **不清 requires_refund 布尔**：它是"曾被打标"的审计痕迹，只增不减；
-- 且 ck_refund_state 要求 state<>'none' 时 flag=1，写 0 会直接破坏约束。
-- 前置状态由调用方按"处理方式"给出（见 billing.RefundRequirementResolution.fromStates）：
-- 否则运营可以对着"还没退款"的账单声称"已退款"，把状态直接推到终态。
UPDATE billing_invoices
SET requires_refund_state     = 'cleared',
    requires_refund_note      = COALESCE(NULLIF(sqlc.arg('note'), ''), requires_refund_note),
    requires_refund_cleared_at = CURRENT_TIMESTAMP(3),
    updated_at                = CURRENT_TIMESTAMP(3)
WHERE id = sqlc.arg('id')
  AND requires_refund_state IN (sqlc.slice('from_states'));

-- name: LockInvoiceRefundState :one
-- 清除退款标记前的行锁读（只取状态一列）。
-- **必须在事务内调用**：与 LockInvoiceForReversal 同一理由——行锁在自动提交下
-- 语句结束即释放，「复核前置状态 → CAS 写入」之间会出现并发窗口。
SELECT requires_refund_state
FROM billing_invoices
WHERE id = ?
FOR UPDATE;

-- ─────────────────────────────────────────────────────────────
-- 跨域只读投影
-- ─────────────────────────────────────────────────────────────

-- name: ListProvisionAttemptsForServices :many
-- 服务实例的最近一次开通尝试结果（只读投影 provisioning 域）。
--
-- 每个 service_id 只取第一条（ORDER BY 已把最近的排在最前），
-- 因此这里不写 LIMIT 之外的分组逻辑，由调用方按 service_id 首次出现去重。
SELECT service_id, attempt_status
FROM provisioning_service_provision_attempts
WHERE service_id IN (sqlc.slice('service_ids'))
ORDER BY service_id ASC, attempted_at DESC, id DESC;

-- name: ListIdentityUserBriefs :many
-- 会员摘要（只读投影 identity 域）。
--
-- **只查 phone_masked，不查 phone**：完整手机号没有任何管理端列表展示需求，
-- 多回一列就多一份泄露面。
--
-- **不过滤 deleted_at**：管理端要能在历史订单/账单上看到已注销账号的归属；
-- 过滤掉会让这些行显示成"没有用户"（`user: null`），运营无法判断原始归属。
SELECT id, account, display_name, phone_masked, customer_type
FROM identity_users
WHERE id IN (sqlc.slice('ids'));
