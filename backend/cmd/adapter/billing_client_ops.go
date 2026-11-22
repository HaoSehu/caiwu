package adapter

// 客户端计费补全的仓储适配器：取消账单 / 取消订单 / 查支付 / 写明细 / 下单幂等。
//
// # 对应关系
//
//	BillingInvoiceCancelRepo  → billing.InvoiceCancelWriter
//	                          → billing.PendingPaymentLister
//	                          → billing.InvoicePaymentReader
//	BillingOrderCancelRepo    → billing.OrderForUpdater
//	                          → billing.OrderCancelWriter
//	BillingInvoiceItemRepo    → billing.InvoiceItemWriter
//	BillingCreateIdempotency  → billing.CreateIdempotency
//	CatalogProductPricer      → billing.ProductPricer
//	BillingCouponResolver     → billing.CouponResolver + billing.FirstOrderChecker
//
// # 为什么手写 SQL
//
// 与 `billing.go` 顶部同一条理由：sqlc 生成的查询列集不全，且本文件需要
// 「CAS + 条件更新」这类形状（`UPDATE … WHERE … AND status = ?`），
// 直接以常量 SQL 表达最清楚，测试可用 sqlmock 逐字断言。
// 对应的查询声明同时登记在 `db/queries/billing/client_ops.sql`，供 sqlc 生成，
// 但适配器**不依赖**生成物（`db/gen/querier.go` 只能由协调者串行重生成）。
//
// # 事务
//
// 所有写方法都经 `billingConn` 取连接：服务层用 `BillingTxRunner` 开了事务，
// 这些写必须落在同一事务里，否则「取消账单 + 级联取消订单」不再原子。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
)

// errClientOpsNotReady 是零值适配器被调用时的错误。
var errClientOpsNotReady = errors.New(
	"adapter: 客户端计费仓储未初始化（请用 NewBillingInvoiceCancelRepo / NewBillingOrderCancelRepo 构造）")

// ─────────────────────────────────────────────────────────────
// 账单取消 + 支付查询
// ─────────────────────────────────────────────────────────────

// BillingInvoiceCancelRepo 实现账单取消的读写能力。
//
// 复用 `billingInvoiceColumns` / `billingInvoiceRow` / `toBillingInvoice`
// （定义在 billing.go）：同一份列集与同一份行映射，避免「取消路径读到的账单
// 与查询路径读到的账单字段不一致」。
type BillingInvoiceCancelRepo struct {
	db *sql.DB
}

// NewBillingInvoiceCancelRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingInvoiceCancelRepo(db *sql.DB) (*BillingInvoiceCancelRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingInvoiceCancelRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期就暴露。
var (
	_ billing.InvoiceCancelWriter  = (*BillingInvoiceCancelRepo)(nil)
	_ billing.PendingPaymentLister = (*BillingInvoiceCancelRepo)(nil)
	_ billing.InvoicePaymentReader = (*BillingInvoiceCancelRepo)(nil)
)

// GetInvoiceForRead 按 ID 读账单；不存在返回 `billing.ErrInvoiceNotFound`。
//
// 刻意**不**在这里把「不存在」翻译成 `ErrPaymentNotFound`：
// 那层统一由 `InvoicePaymentQueryService.Get` 做，适配器只如实回答账单是否存在。
func (r *BillingInvoiceCancelRepo) GetInvoiceForRead(ctx context.Context, invoiceID uint64) (*billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errClientOpsNotReady
	}
	var row billingInvoiceRow
	err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getBillingInvoiceSQL, invoiceID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("adapter: 读取账单 %d 失败: %w", invoiceID, err)
	}
	return toBillingInvoice(&row)
}

// GetPaymentForRead 按 ID 读支付记录；不存在返回 `billing.ErrPaymentNotFound`。
//
// 与 `BillingPaymentRepo.GetByID` 的契约（不存在返回 `(nil, nil)`）不同：
// 那个服务于 `PaymentService`（它自己判 nil），本方法服务于查询用例
// （它需要区分「不存在」与「存储故障」，用哨兵更直接）。
func (r *BillingInvoiceCancelRepo) GetPaymentForRead(ctx context.Context, paymentID uint64) (*billing.Payment, error) {
	if r == nil || r.db == nil {
		return nil, errClientOpsNotReady
	}
	var row billingPaymentRow
	err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getBillingPaymentSQL, paymentID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrPaymentNotFound
		}
		return nil, fmt.Errorf("adapter: 读取支付记录 %d 失败: %w", paymentID, err)
	}
	p, cerr := toBillingPayment(&row)
	if cerr != nil {
		return nil, cerr
	}
	if p == nil {
		return nil, billing.ErrPaymentNotFound
	}
	return p, nil
}

// CountPendingForInvoice 统计账单下 pending 支付单数量。
//
// 用 COUNT(*) 而不是「列出再数」：本方法只用于「是否 > 0」的判断，
// 列出全部支付记录会在大账单上产生无谓的行传输。
func (r *BillingInvoiceCancelRepo) CountPendingForInvoice(ctx context.Context, invoiceID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errClientOpsNotReady
	}
	var n int64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, countPendingPaymentsByInvoiceSQL, invoiceID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计账单 %d 待支付单失败: %w", invoiceID, err)
	}
	return n, nil
}

// CountPendingForOrder 统计订单（含其全部账单）下 pending 支付单数量。
func (r *BillingInvoiceCancelRepo) CountPendingForOrder(ctx context.Context, orderID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errClientOpsNotReady
	}
	var n int64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, countPendingPaymentsByOrderSQL, orderID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计订单 %d 待支付单失败: %w", orderID, err)
	}
	return n, nil
}

// CancelUnpaidInvoice 以 CAS 把账单从 unpaid 推进到 cancelled。
//
// CAS 条件三选一都不行，必须**同时**满足：
//   - `status = 'unpaid'`：paid/refunded 不允许取消；
//   - `paid_cents = 0`：已收款不取消（服务层已判，这里是与并发写入赛跑的第二道）；
//   - `cancelled_at IS NULL`：防御性，正常路径不会出现「unpaid 但已写取消时间」。
//
// 返回受影响行数，0 行由服务层转 409（并发推进）而不是当成成功。
func (r *BillingInvoiceCancelRepo) CancelUnpaidInvoice(ctx context.Context, invoiceID uint64, at time.Time) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errClientOpsNotReady
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, cancelUnpaidInvoiceSQL, at, at, invoiceID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 取消账单 %d 失败: %w", invoiceID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取账单 %d 取消行数失败: %w", invoiceID, err)
	}
	return n, nil
}

// CancelPendingOrderOfInvoice 取消账单所属的 pending 订单。
//
// 「该订单不存在其他已付/已退账单」是硬前提：一单多账单时，
// 取消其中一张未付账单不应毁掉已付款的购买契约。
// 用 `NOT EXISTS (SELECT 1 FROM billing_invoices …)` 表达，且把**本次账单本身**
// 排除在「其他账单」之外（它此刻刚被置为 cancelled，不计入 blocking）。
func (r *BillingInvoiceCancelRepo) CancelPendingOrderOfInvoice(ctx context.Context, invoiceID uint64, at time.Time) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errClientOpsNotReady
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, cancelPendingOrderOfInvoiceSQL, at, invoiceID, invoiceID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 取消账单 %d 的挂单失败: %w", invoiceID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取账单 %d 的挂单取消行数失败: %w", invoiceID, err)
	}
	return n, nil
}

// cancelUnpaidInvoiceSQL 只改状态与时间戳，**不动金额列**：
// 取消是状态事实，不是金额调整；改金额会破坏 `ck_invoice_amounts` 的恒等式。
const cancelUnpaidInvoiceSQL = `
UPDATE billing_invoices
SET status = 'cancelled', cancelled_at = ?, updated_at = ?
WHERE id = ? AND status = 'unpaid' AND paid_cents = 0 AND cancelled_at IS NULL`

// cancelPendingOrderOfInvoiceSQL 用账单反查订单并取消。
//
// `NOT EXISTS` 子查询排除本次账单（它已被置 cancelled，不会再命中 `status IN ('paid','refunded')`，
// 但仍显式写 `i2.id <> ?` 以表达「其他账单」的语义，不依赖调用顺序）。
const cancelPendingOrderOfInvoiceSQL = `
UPDATE billing_orders o
JOIN billing_invoices i ON i.order_id = o.id
SET o.status = 'cancelled', o.cancelled_at = ?, o.updated_at = UTC_TIMESTAMP(3)
WHERE i.id = ?
  AND o.status = 'pending'
  AND NOT EXISTS (
    SELECT 1 FROM billing_invoices i2
    WHERE i2.order_id = o.id AND i2.id <> ? AND i2.status IN ('paid','refunded')
  )`

const countPendingPaymentsByInvoiceSQL = `
SELECT COUNT(*) FROM billing_payments
WHERE invoice_id = ? AND status = 'pending'`

// countPendingPaymentsByOrderSQL 经账单关联到订单：
// `billing_payments.order_id` 是可空冗余列（旧数据可能没写），
// 按 `invoice_id → billing_invoices.order_id` 关联才是权威口径。
const countPendingPaymentsByOrderSQL = `
SELECT COUNT(*) FROM billing_payments p
JOIN billing_invoices i ON i.id = p.invoice_id
WHERE i.order_id = ? AND p.status = 'pending'`

// ─────────────────────────────────────────────────────────────
// 订单取消
// ─────────────────────────────────────────────────────────────

// BillingOrderCancelRepo 实现订单取消的读写能力。
type BillingOrderCancelRepo struct {
	db *sql.DB
}

// NewBillingOrderCancelRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingOrderCancelRepo(db *sql.DB) (*BillingOrderCancelRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingOrderCancelRepo{db: db}, nil
}

var (
	_ billing.OrderForUpdater   = (*BillingOrderCancelRepo)(nil)
	_ billing.OrderCancelWriter = (*BillingOrderCancelRepo)(nil)
)

// GetForUpdate 在事务内行锁读订单。
//
// **必须在事务内调用**：行锁只在事务结束时释放；autocommit 下锁在语句结束即丢，
// 「读到 pending → 写 cancelled」的保护就形同虚设。
func (r *BillingOrderCancelRepo) GetForUpdate(ctx context.Context, orderID uint64) (*billing.Order, error) {
	if r == nil || r.db == nil {
		return nil, errClientOpsNotReady
	}
	if scopeFrom(ctx) == nil {
		return nil, errors.New("adapter: GetForUpdate 必须在事务内调用（当前无事务作用域）")
	}
	var row billingOrderRow
	err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getBillingOrderForUpdateSQL, orderID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrOrderNotFound
		}
		return nil, fmt.Errorf("adapter: 行锁读取订单 %d 失败: %w", orderID, err)
	}
	return toBillingOrder(&row)
}

// CancelPendingOrder 以 CAS 把订单从 pending 推进到 cancelled。
//
// `NOT EXISTS` 保证「订单下没有任何已付/已退账单」：订单已收款却改成 cancelled
// 会留下悬空收款，且账单侧仍是 paid，两个状态互相矛盾。
func (r *BillingOrderCancelRepo) CancelPendingOrder(ctx context.Context, orderID uint64, at time.Time) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errClientOpsNotReady
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, cancelPendingOrderSQL, at, orderID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 取消订单 %d 失败: %w", orderID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取订单 %d 取消行数失败: %w", orderID, err)
	}
	return n, nil
}

// CancelUnpaidInvoicesOfOrder 级联取消订单下的全部未付账单。
//
// 条件与账单取消端点一致（`unpaid` + `paid_cents = 0`），
// 已付/已退账单绝不会被这一条 SQL 波及。
func (r *BillingOrderCancelRepo) CancelUnpaidInvoicesOfOrder(ctx context.Context, orderID uint64, at time.Time) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errClientOpsNotReady
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, cancelUnpaidInvoicesOfOrderSQL, at, at, orderID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 级联取消订单 %d 的账单失败: %w", orderID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取订单 %d 的账单取消行数失败: %w", orderID, err)
	}
	return n, nil
}

const getBillingOrderForUpdateSQL = `
SELECT ` + billingOrderColumns + `
FROM billing_orders
WHERE id = ?
FOR UPDATE`

// cancelPendingOrderSQL 的 `NOT EXISTS` 与 `cancelPendingOrderOfInvoiceSQL` 同向，
// 只是从订单侧出发：任何一张账单已付/已退，整个订单就不能被取消。
const cancelPendingOrderSQL = `
UPDATE billing_orders o
SET o.status = 'cancelled', o.cancelled_at = ?, o.updated_at = UTC_TIMESTAMP(3)
WHERE o.id = ? AND o.status = 'pending'
  AND NOT EXISTS (
    SELECT 1 FROM billing_invoices i
    WHERE i.order_id = o.id AND i.status IN ('paid','refunded')
  )`

const cancelUnpaidInvoicesOfOrderSQL = `
UPDATE billing_invoices
SET status = 'cancelled', cancelled_at = ?, updated_at = ?
WHERE order_id = ? AND status = 'unpaid' AND paid_cents = 0`

// ─────────────────────────────────────────────────────────────
// 账单明细
// ─────────────────────────────────────────────────────────────

// BillingInvoiceItemRepo 实现 `billing.InvoiceItemWriter`。
type BillingInvoiceItemRepo struct {
	db *sql.DB
}

// NewBillingInvoiceItemRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingInvoiceItemRepo(db *sql.DB) (*BillingInvoiceItemRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingInvoiceItemRepo{db: db}, nil
}

var _ billing.InvoiceItemWriter = (*BillingInvoiceItemRepo)(nil)

// InsertItems 批量写账单明细。
//
// 逐行 Exec 而不是一条多值 INSERT：明细行数上限 100，逐行只多几次往返，
// 换来「第几行写失败」可直接定位；多值 INSERT 只能告诉你「整批失败」。
//
// 表上有 `fk_item_invoice`（ON DELETE CASCADE），invoice_id 必须已存在——
// 服务层保证明细与账单在同一事务内、账单先写。
func (r *BillingInvoiceItemRepo) InsertItems(ctx context.Context, invoiceID uint64, items []billing.InvoiceItem) error {
	if r == nil || r.db == nil {
		return errClientOpsNotReady
	}
	if invoiceID == 0 {
		return errors.New("adapter: 账单明细必须带正的账单 ID")
	}
	if len(items) == 0 {
		return errors.New("adapter: 账单明细不能为空")
	}
	conn := billingConn(ctx, r.db)
	for i := range items {
		it := &items[i]
		if it.InvoiceID != 0 && it.InvoiceID != invoiceID {
			return fmt.Errorf("adapter: 第 %d 行明细的 invoice_id=%d 与目标账单 %d 不一致",
				i+1, it.InvoiceID, invoiceID)
		}
		var meta any
		if len(it.Meta) > 0 {
			// 逐行校验 JSON：`meta_json` 是 JSON 列，非法内容会被 DB 拒绝，
			// 但那个报错只有 SQLSTATE，定位成本远高于这里的一句说明。
			if !json.Valid(it.Meta) {
				return fmt.Errorf("adapter: 第 %d 行明细的 meta 不是合法 JSON", i+1)
			}
			meta = it.Meta
		}
		_, err := conn.ExecContext(ctx, insertInvoiceItemSQL,
			invoiceID,
			it.Name,
			it.Type,
			it.Quantity,
			it.UnitPriceCents,
			it.DiscountAmountCents,
			it.LineAmountCents,
			meta,
		)
		if err != nil {
			return fmt.Errorf("adapter: 写入账单 %d 的第 %d 行明细失败: %w", invoiceID, i+1, err)
		}
	}
	return nil
}

const insertInvoiceItemSQL = `
INSERT INTO billing_invoice_items (
  invoice_id, item_name, item_type, quantity,
  unit_price_cents, discount_amount_cents, line_amount_cents, meta_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

// ─────────────────────────────────────────────────────────────
// 下单幂等（复用 finance_operations）
// ─────────────────────────────────────────────────────────────

// BillingCreateIdempotency 用 `finance.OperationService` 实现下单幂等。
//
// 为什么复用 finance_operations 而不是新建表：`uk_scope_actor_key`
// （scope, actor_type, actor_id, request_key）与 `Begin/Finish` 的
// 条件更新语义都已实现并测试，新建一张表等于把同一套语义写两遍
// （侦察结论：全仓没有任何 idempot 表，platform/idempotency 只有接口无实现）。
//
// scope 用 `billing.create_invoice`：scope 参与唯一键，不同业务场景即使
// 客户端撞键也不会互相干扰（`HashRequest` 也把 scope 混进摘要）。
type BillingCreateIdempotency struct {
	ops *finance.OperationService
}

// createInvoiceScope 是下单幂等记录的 scope。
const createInvoiceScope = "billing.create_invoice"

// NewBillingCreateIdempotency 构造；nil 服务直接拒绝（fail-closed）。
func NewBillingCreateIdempotency(ops *finance.OperationService) (*BillingCreateIdempotency, error) {
	if ops == nil {
		return nil, errors.New("adapter: *finance.OperationService 不能为 nil")
	}
	return &BillingCreateIdempotency{ops: ops}, nil
}

var _ billing.CreateIdempotency = (*BillingCreateIdempotency)(nil)

// Begin 占用幂等键。
func (b *BillingCreateIdempotency) Begin(
	ctx context.Context,
	key string,
	payload []byte,
	userID uint64,
) (uint64, *billing.CreateReplay, error) {
	if b == nil || b.ops == nil {
		return 0, nil, errors.New("adapter: 下单幂等未初始化")
	}
	res, err := b.ops.Begin(ctx, &finance.Operation{
		Scope:       createInvoiceScope,
		ActorType:   "client",
		ActorID:     userID,
		RequestKey:  key,
		RequestHash: finance.HashRequest(createInvoiceScope, payload),
		Status:      finance.OpProcessing,
	})
	if err != nil {
		return 0, nil, err
	}
	if res.Replay != nil {
		invoiceID, derr := decodeCreateReplay(res.Replay.ResultJSON)
		if derr != nil {
			return 0, nil, derr
		}
		return 0, &billing.CreateReplay{InvoiceID: invoiceID}, nil
	}
	return res.ID, nil, nil
}

// Succeed 记录首次结果（账单 ID），供后续同键重放。
func (b *BillingCreateIdempotency) Succeed(ctx context.Context, token, invoiceID uint64) error {
	if b == nil || b.ops == nil {
		return errors.New("adapter: 下单幂等未初始化")
	}
	buf, err := json.Marshal(map[string]uint64{"invoice_id": invoiceID})
	if err != nil {
		return fmt.Errorf("adapter: 序列化下单幂等结果失败: %w", err)
	}
	return b.ops.Succeed(ctx, token, buf)
}

// Fail 记录失败（允许同键重试）。
func (b *BillingCreateIdempotency) Fail(ctx context.Context, token uint64, cause error) error {
	if b == nil || b.ops == nil {
		return errors.New("adapter: 下单幂等未初始化")
	}
	return b.ops.Fail(ctx, token, cause)
}

// decodeCreateReplay 从首次结果里取出生效的账单 ID。
//
// 结果缺失或字段缺失都按**实现缺陷**报错（而不是退化成「重新下单」）：
// 退化成重新下单会让一次重放变成第二张账单，正是幂等要防的事。
func decodeCreateReplay(raw []byte) (uint64, error) {
	if len(raw) == 0 {
		return 0, errors.New("adapter: 下单幂等记录缺少结果（无法重放，需人工核对）")
	}
	var payload struct {
		InvoiceID uint64 `json:"invoice_id"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0, fmt.Errorf("adapter: 下单幂等结果无法解析: %w", err)
	}
	if payload.InvoiceID == 0 {
		return 0, errors.New("adapter: 下单幂等结果缺少账单 ID（无法重放，需人工核对）")
	}
	return payload.InvoiceID, nil
}

// ─────────────────────────────────────────────────────────────
// 充值幂等（复用 finance_operations）
// ─────────────────────────────────────────────────────────────

// BillingRechargeIdempotency 用 `finance.OperationService` 实现充值幂等。
//
// 与 `BillingCreateIdempotency` 同一裁决：`finance_operations` 的
// `(scope, actor_type, actor_id, request_key)` 唯一键与 `Begin/Finish`
// 条件更新语义已经实现并测试，新建一张幂等表等于把同一套语义写两遍。
//
// **使用独立 scope**（`billing.create_recharge`）：scope 参与唯一键，
// 因此「充值」与「下单」即使客户端撞了同一个键也互不干扰（`HashRequest`
// 也把 scope 混进摘要）。
type BillingRechargeIdempotency struct {
	ops *finance.OperationService
}

// createRechargeScope 是充值幂等记录的 scope。
const createRechargeScope = "billing.create_recharge"

// NewBillingRechargeIdempotency 构造；nil 服务直接拒绝（fail-closed）。
func NewBillingRechargeIdempotency(ops *finance.OperationService) (*BillingRechargeIdempotency, error) {
	if ops == nil {
		return nil, errors.New("adapter: *finance.OperationService 不能为 nil")
	}
	return &BillingRechargeIdempotency{ops: ops}, nil
}

var _ billing.RechargeIdempotency = (*BillingRechargeIdempotency)(nil)

// Begin 占用充值幂等键。
func (b *BillingRechargeIdempotency) Begin(
	ctx context.Context,
	key string,
	payload []byte,
	userID uint64,
) (uint64, *billing.RechargeReplay, error) {
	if b == nil || b.ops == nil {
		return 0, nil, errors.New("adapter: 充值幂等未初始化")
	}
	res, err := b.ops.Begin(ctx, &finance.Operation{
		Scope:       createRechargeScope,
		ActorType:   "client",
		ActorID:     userID,
		RequestKey:  key,
		RequestHash: finance.HashRequest(createRechargeScope, payload),
		Status:      finance.OpProcessing,
	})
	if err != nil {
		return 0, nil, err
	}
	if res.Replay != nil {
		replay, derr := decodeRechargeReplay(res.Replay.ResultJSON)
		if derr != nil {
			return 0, nil, derr
		}
		return 0, replay, nil
	}
	return res.ID, nil, nil
}

// Succeed 记录首次结果（账单 + 支付单 ID），供后续同键重放。
func (b *BillingRechargeIdempotency) Succeed(ctx context.Context, token uint64, replay *billing.RechargeReplay) error {
	if b == nil || b.ops == nil {
		return errors.New("adapter: 充值幂等未初始化")
	}
	if replay == nil || replay.InvoiceID == 0 || replay.PaymentID == 0 {
		return errors.New("adapter: 充值幂等结果缺少账单/支付单 ID（拒绝写入不可重放的结果）")
	}
	buf, err := json.Marshal(map[string]uint64{
		"invoice_id": replay.InvoiceID,
		"payment_id": replay.PaymentID,
	})
	if err != nil {
		return fmt.Errorf("adapter: 序列化充值幂等结果失败: %w", err)
	}
	return b.ops.Succeed(ctx, token, buf)
}

// Fail 记录失败（允许同键重试）。
func (b *BillingRechargeIdempotency) Fail(ctx context.Context, token uint64, cause error) error {
	if b == nil || b.ops == nil {
		return errors.New("adapter: 充值幂等未初始化")
	}
	return b.ops.Fail(ctx, token, cause)
}

// decodeRechargeReplay 从首次结果里取出账单与支付单 ID。
//
// 结果缺失或字段缺失都按**实现缺陷**报错（而不是退化成「重新创建」）：
// 退化成重新创建会让一次重放变成第二张充值单——正是幂等要防的事。
func decodeRechargeReplay(raw []byte) (*billing.RechargeReplay, error) {
	if len(raw) == 0 {
		return nil, errors.New("adapter: 充值幂等记录缺少结果（无法重放，需人工核对）")
	}
	var payload struct {
		InvoiceID uint64 `json:"invoice_id"`
		PaymentID uint64 `json:"payment_id"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("adapter: 充值幂等结果无法解析: %w", err)
	}
	if payload.InvoiceID == 0 || payload.PaymentID == 0 {
		return nil, errors.New("adapter: 充值幂等结果缺少账单/支付单 ID（无法重放，需人工核对）")
	}
	return &billing.RechargeReplay{InvoiceID: payload.InvoiceID, PaymentID: payload.PaymentID}, nil
}
