package adapter

// billing 域仓储适配器。
//
// # 为什么拆成三个类型
//
// `OrderRepository.Get` 与 `InvoiceRepository.Get` 同名但返回不同实体，
// `OrderWriter.Insert` 与 `InvoiceWriter.Insert` 同理——Go 不允许一个结构体
// 出现两个同名方法，因此订单、账单、支付各一个适配器。
//
// # 为什么大量使用手写 SQL 而不是全部走 sqlc
//
// 生成的分页查询只选了展示所需的列：`ListOrdersByUser` 不含
// refunded_at / cancelled_at，`ListInvoicesByUser` 不含
// requires_refund_state / fulfillment_pending，`ListInvoicesRequiringRefund`
// 甚至没有 currency。把缺列映射成零值等于**伪造事实**：
// 「已退款订单」会显示成「未退款」，「flagged 账单」会显示成「未打标」。
// 因此列表查询与详情共用同一份完整列集与同一个行结构（见 billingOrderRow /
// billingInvoiceRow），sqlc 只用于纯计数（列集无歧义）。
//
// 本包仍然**只做形状转换与事务边界**：金额恒等式、状态机、归属校验全部由
// billing 域判定。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/billing"
)

// errBillingAdapterNotReady 表示零值适配器（绕过构造函数）调用方法。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 HTTP handler 里会被兜底成
// 500，把装配错误伪装成服务端 bug。
var errBillingAdapterNotReady = errors.New(
	"adapter: billing 仓储适配器未初始化（请用 NewBillingOrderRepo / NewBillingInvoiceRepo / NewBillingPaymentRepo 构造）")

// billingScanner 是 *sql.Row 与 *sql.Rows 的公共扫描面，让同一份列顺序
// 既能用于详情查询也能用于列表查询，避免两处漂移。
type billingScanner interface {
	Scan(dest ...any) error
}

// ─────────────────────────────────────────────────────────────
// 订单
// ─────────────────────────────────────────────────────────────

// BillingOrderRepo 把 `dbgen.Queries` 适配成 `billing.OrderRepository` 与
// `billing.OrderWriter`。
type BillingOrderRepo struct {
	db *sql.DB
}

// NewBillingOrderRepo 构造订单适配器；nil DB 直接拒绝（fail-closed）。
func NewBillingOrderRepo(db *sql.DB) (*BillingOrderRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingOrderRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期就暴露。
var (
	_ billing.OrderRepository = (*BillingOrderRepo)(nil)
	_ billing.OrderWriter     = (*BillingOrderRepo)(nil)
)

// billingOrderColumns 是订单的完整列集（详情与列表共用）。
const billingOrderColumns = `
  id, order_no, user_id, product_id, type, status, currency,
  amount_cents, discount_cents, member_discount_cents,
  paid_cents, refund_cents, billing_cycle, quantity,
  product_snapshot,
  service_id, paid_at, refunded_at, cancelled_at, created_at`

// billingOrderRow 是订单行的原始形状（NULL 语义保留在 sql.Null* 里）。
type billingOrderRow struct {
	ID                  uint64
	OrderNo             string
	UserID              uint64
	ProductID           sql.NullInt64
	Type                string
	Status              string
	Currency            string
	AmountCents         int64
	DiscountCents       int64
	MemberDiscountCents int64
	PaidCents           int64
	RefundCents         int64
	BillingCycle        sql.NullString
	Quantity            uint32
	ProductSnapshot     []byte
	ServiceID           sql.NullInt64
	PaidAt              sql.NullTime
	RefundedAt          sql.NullTime
	CancelledAt         sql.NullTime
	CreatedAt           time.Time
}

// scan 按 billingOrderColumns 的列顺序填充。
func (r *billingOrderRow) scan(s billingScanner) error {
	return s.Scan(
		&r.ID, &r.OrderNo, &r.UserID, &r.ProductID, &r.Type, &r.Status, &r.Currency,
		&r.AmountCents, &r.DiscountCents, &r.MemberDiscountCents,
		&r.PaidCents, &r.RefundCents, &r.BillingCycle, &r.Quantity,
		&r.ProductSnapshot,
		&r.ServiceID, &r.PaidAt, &r.RefundedAt, &r.CancelledAt, &r.CreatedAt,
	)
}

// Get 按主键读订单；不存在返回 `billing.ErrOrderNotFound`。
func (r *BillingOrderRepo) Get(ctx context.Context, id uint64) (*billing.Order, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	var row billingOrderRow
	if err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getBillingOrderSQL, id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrOrderNotFound
		}
		return nil, fmt.Errorf("adapter: 读取订单 %d 失败: %w", id, err)
	}
	return toBillingOrder(&row)
}

// ListByUser 按用户分页列订单（主键倒序）。
func (r *BillingOrderRepo) ListByUser(ctx context.Context, userID uint64, sortField string, desc bool, limit, offset int32) ([]billing.Order, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listBillingOrdersByUserSQL(sortField, desc), userID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询用户 %d 的订单失败: %w", userID, err)
	}
	defer rows.Close()

	out := make([]billing.Order, 0)
	for rows.Next() {
		var row billingOrderRow
		if serr := row.scan(rows); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描订单行失败: %w", serr)
		}
		o, cerr := toBillingOrder(&row)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, *o)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历订单结果集失败: %w", rerr)
	}
	return out, nil
}

// CountByUser 统计用户订单数。
//
// 计数也必须经 billingConn：`PlaceOrderService` 只在事务里写订单，若计数走
// 另一条连接，事务内读到的将是「尚未提交」的旧值（甚至被 InnoDB 的
// REPEATABLE READ 快照挡住）。
func (r *BillingOrderRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	var total int64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, countBillingOrdersByUserSQL, userID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计用户 %d 的订单数失败: %w", userID, err)
	}
	return total, nil
}

// Insert 写入订单并回填自增 ID。
//
// **product_snapshot 写 '{}'**：`billing.Order` 目前不携带下单快照字段，
// 而该列 NOT NULL（schema 注释明确「全空时写 '{}'」）。这里选择写入文档化的
// 「空快照」而不是伪造内容——伪造会让历史订单看起来有快照却无从追溯。
// 域模型补上快照字段后，本方法应改为搬运真实快照（已记录在任务队列）。
func (r *BillingOrderRepo) Insert(ctx context.Context, o *billing.Order) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	if o == nil {
		return 0, errors.New("adapter: 订单不能为 nil")
	}
	// product_snapshot 列是 NOT NULL JSON：空切片会以「不是合法 JSON」被拒。
	// 域层已校验非空，这里是适配器出口的最后一道兜底。
	snapshot := o.ProductSnapshot
	if len(snapshot) == 0 {
		return 0, errors.New("adapter: 订单缺少 product_snapshot（下单必须冻结商品快照）")
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertBillingOrderSQL,
		o.OrderNo,
		o.UserID,
		nullU64Arg(o.ProductID),
		snapshot,
		o.Type,
		string(o.Status),
		o.Currency,
		o.AmountCents,
		o.DiscountCents,
		o.MemberDiscountCents,
		o.PaidCents,
		o.RefundCents,
		nullStringArg(billingOptionalString(o.BillingCycle)),
		o.Quantity,
		nullU64Arg(o.ServiceID),
		nullTimeArg(o.PaidAt),
		nullTimeArg(o.RefundedAt),
		nullTimeArg(o.CancelledAt),
		o.CreatedAt,
	)
	if err != nil {
		if isDuplicateKey(err) {
			// 订单号有唯一键（uk_order_no）：冲突说明单号被重复生成，
			// 调用方应重新生成而不是当成「已存在」继续。
			return 0, fmt.Errorf("adapter: 订单号 %s 已存在（唯一键冲突）: %w", o.OrderNo, err)
		}
		return 0, fmt.Errorf("adapter: 插入订单失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取订单自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入订单后得到非法自增 ID %d", id)
	}
	o.ID = uint64(id)
	return o.ID, nil
}

// toBillingOrder 把行转成域模型；无符号列出现负值视为数据异常。
func toBillingOrder(row *billingOrderRow) (*billing.Order, error) {
	productID, err := nullUint64(row.ProductID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 订单 %d 的 product_id 非法: %w", row.ID, err)
	}
	serviceID, err := nullUint64(row.ServiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 订单 %d 的 service_id 非法: %w", row.ID, err)
	}
	return &billing.Order{
		ID:                  row.ID,
		OrderNo:             row.OrderNo,
		UserID:              row.UserID,
		ProductID:           productID,
		Type:                row.Type,
		Status:              billing.OrderStatus(row.Status),
		Currency:            row.Currency,
		AmountCents:         row.AmountCents,
		DiscountCents:       row.DiscountCents,
		MemberDiscountCents: row.MemberDiscountCents,
		PaidCents:           row.PaidCents,
		RefundCents:         row.RefundCents,
		BillingCycle:        billingCycleString(row.BillingCycle),
		Quantity:            row.Quantity,
		ProductSnapshot:     row.ProductSnapshot,
		ServiceID:           serviceID,
		PaidAt:              nullTimePtr(row.PaidAt),
		RefundedAt:          nullTimePtr(row.RefundedAt),
		CancelledAt:         nullTimePtr(row.CancelledAt),
		CreatedAt:           row.CreatedAt,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 账单
// ─────────────────────────────────────────────────────────────

// BillingInvoiceRepo 把 `dbgen.Queries` 适配成 `billing.InvoiceRepository` 与
// `billing.InvoiceWriter`。
type BillingInvoiceRepo struct {
	db *sql.DB
}

// NewBillingInvoiceRepo 构造账单适配器；nil DB 直接拒绝（fail-closed）。
func NewBillingInvoiceRepo(db *sql.DB) (*BillingInvoiceRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingInvoiceRepo{db: db}, nil
}

// 编译期断言。
var (
	_ billing.InvoiceRepository  = (*BillingInvoiceRepo)(nil)
	_ billing.InvoiceWriter      = (*BillingInvoiceRepo)(nil)
	_ billing.InvoiceUpdater     = (*BillingInvoiceRepo)(nil)
	_ billing.InvoiceFreshReader = (*BillingInvoiceRepo)(nil)
	// 支付与混付的构造器要求「账单仓储同时能行锁读」——把这条要求钉在
	// 适配器侧：若将来有人为 `InvoiceRepository` 换了实现却忘了 `GetForUpdate`，
	// 支付服务会在启动期拒绝构造（见 `NewInvoicePaymentService`）。
	_ billing.InvoiceLockedReader = (*BillingInvoiceRepo)(nil)
)

// billingInvoiceColumns 是账单的完整列集（详情与所有列表共用）。
const billingInvoiceColumns = `
  id, invoice_no, user_id, order_id, origin_invoice_id, product_id,
  type, status, currency, billing_cycle, quantity,
  amount_cents, discount_cents, member_discount_cents,
  payable_cents, paid_cents, refund_cents,
  due_at, paid_at, cancelled_at,
  fulfillment_pending, requires_refund, requires_refund_state,
  created_at, updated_at`

// billingInvoiceRow 是账单行的原始形状。
type billingInvoiceRow struct {
	ID                  uint64
	InvoiceNo           string
	UserID              uint64
	OrderID             sql.NullInt64
	OriginInvoiceID     sql.NullInt64
	ProductID           sql.NullInt64
	Type                string
	Status              string
	Currency            string
	BillingCycle        sql.NullString
	Quantity            uint32
	AmountCents         int64
	DiscountCents       int64
	MemberDiscountCents int64
	PayableCents        int64
	PaidCents           int64
	RefundCents         int64
	DueAt               sql.NullTime
	PaidAt              sql.NullTime
	CancelledAt         sql.NullTime
	FulfillmentPending  bool
	RequiresRefund      bool
	RequiresRefundState string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// scan 按 billingInvoiceColumns 的列顺序填充。
func (r *billingInvoiceRow) scan(s billingScanner) error {
	return s.Scan(
		&r.ID, &r.InvoiceNo, &r.UserID, &r.OrderID, &r.OriginInvoiceID, &r.ProductID,
		&r.Type, &r.Status, &r.Currency, &r.BillingCycle, &r.Quantity,
		&r.AmountCents, &r.DiscountCents, &r.MemberDiscountCents,
		&r.PayableCents, &r.PaidCents, &r.RefundCents,
		&r.DueAt, &r.PaidAt, &r.CancelledAt,
		&r.FulfillmentPending, &r.RequiresRefund, &r.RequiresRefundState,
		&r.CreatedAt, &r.UpdatedAt,
	)
}

// Get 按主键读账单；不存在返回 `billing.ErrInvoiceNotFound`。
func (r *BillingInvoiceRepo) Get(ctx context.Context, id uint64) (*billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	var row billingInvoiceRow
	if err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getBillingInvoiceSQL, id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("adapter: 读取账单 %d 失败: %w", id, err)
	}
	return toBillingInvoice(&row)
}

// ListByUser 按用户分页列账单（主键倒序）。
func (r *BillingInvoiceRepo) ListByUser(ctx context.Context, userID uint64, sortField string, desc bool, limit, offset int32) ([]billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	return r.queryInvoices(ctx, listBillingInvoicesByUserSQL(sortField, desc), userID, limit, offset)
}

// CountByUser 统计用户账单数。
func (r *BillingInvoiceRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	var total int64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, countBillingInvoicesByUserSQL, userID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计用户 %d 的账单数失败: %w", userID, err)
	}
	return total, nil
}

// ListByOrder 返回某订单的全部账单（主键升序：首付先于补差）。
func (r *BillingInvoiceRepo) ListByOrder(ctx context.Context, orderID uint64) ([]billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	arg, err := nullInt64FromU64Ptr(&orderID)
	if err != nil {
		return nil, err
	}
	return r.queryInvoices(ctx, listBillingInvoicesByOrderSQL, arg)
}

// 履约状态的写路径（`billing.FulfillmentRepository`）。
//
// 全部是单条 UPDATE（行锁由 InnoDB 隐式持有）：契约要求「不得先 SELECT 再 UPDATE」，
// 两步之间状态可能被并发改写。
const (
	markBillingFulfillmentPendingSQL = `
UPDATE billing_invoices
SET fulfillment_pending = 1,
    fulfillment_pending_at = UTC_TIMESTAMP(3),
    fulfillment_cleared_at = NULL,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ?`

	clearBillingFulfillmentPendingSQL = `
UPDATE billing_invoices
SET fulfillment_pending = 0,
    fulfillment_cleared_at = UTC_TIMESTAMP(3),
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ?`

	flagBillingRequiresRefundSQL = `
UPDATE billing_invoices
SET requires_refund = 1,
    requires_refund_state = 'flagged',
    requires_refund_at = COALESCE(requires_refund_at, UTC_TIMESTAMP(3)),
    requires_refund_note = ?,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ?`

	clearBillingRequiresRefundSQL = `
UPDATE billing_invoices
SET requires_refund_state = 'cleared',
    requires_refund_cleared_at = UTC_TIMESTAMP(3),
    requires_refund_note = ?,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ? AND requires_refund_state IN ('flagged', 'in_progress')`
)

// MarkPending 置 `fulfillment_pending=1`。
func (r *BillingInvoiceRepo) MarkPending(ctx context.Context, invoiceID uint64) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	if _, err := billingConn(ctx, r.db).ExecContext(ctx, markBillingFulfillmentPendingSQL, invoiceID); err != nil {
		return fmt.Errorf("adapter: 标记账单 %d 履约待办失败: %w", invoiceID, err)
	}
	return nil
}

// ClearPending 置 `fulfillment_pending=0`。
func (r *BillingInvoiceRepo) ClearPending(ctx context.Context, invoiceID uint64) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	if _, err := billingConn(ctx, r.db).ExecContext(ctx, clearBillingFulfillmentPendingSQL, invoiceID); err != nil {
		return fmt.Errorf("adapter: 清除账单 %d 履约待办失败: %w", invoiceID, err)
	}
	return nil
}

// FlagRequiresRefund 置 flag=1 + state='flagged'；幂等，flag 永不复位。
func (r *BillingInvoiceRepo) FlagRequiresRefund(ctx context.Context, invoiceID uint64, note string) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	if _, err := billingConn(ctx, r.db).ExecContext(ctx, flagBillingRequiresRefundSQL, note, invoiceID); err != nil {
		return fmt.Errorf("adapter: 账单 %d 打退款标记失败: %w", invoiceID, err)
	}
	return nil
}

// ClearRequiresRefund 置 state='cleared'（flag 保持 1）；已 cleared/resolved 时幂等。
func (r *BillingInvoiceRepo) ClearRequiresRefund(ctx context.Context, invoiceID uint64, note string) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	if _, err := billingConn(ctx, r.db).ExecContext(ctx, clearBillingRequiresRefundSQL, note, invoiceID); err != nil {
		return fmt.Errorf("adapter: 账单 %d 清除退款标记失败: %w", invoiceID, err)
	}
	return nil
}

// ListRequiringRefund 返回 `requires_refund_state = 'flagged'` 的账单。
//
// 筛选条件写死在 SQL 里：域契约要求按 **state** 而非 flag 筛，
// 交给调用方传条件等于把这条不变量留在口头。
func (r *BillingInvoiceRepo) ListRequiringRefund(ctx context.Context, limit int32) ([]billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	return r.queryInvoices(ctx, listBillingInvoicesRequiringRefundSQL, limit)
}

// MarkPaid 把账单置为已付并写入累计已付与支付时间（`billing.InvoiceUpdater`）。
//
// **CAS 条件**：`WHERE id = ? AND status = 'unpaid'`。返回受影响行数为 0 表示
// 账单已被并发推进（已付/已取消/已退款），调用方必须把它当成冲突而不是成功——
// 否则并发余额支付会出现「同一账单被扣两次」却只落一次账的静默偏差。
//
// 服务层已在账单锁内重读过状态，这里的 CAS 是第二道防线：
// 行锁保证「读到 unpaid」到「写入 paid」之间没有别人插入，而 CAS 保证
// 即使锁实现有缺陷（如误用了进程内锁），也不会把已付账单改回去。
func (r *BillingInvoiceRepo) MarkPaid(ctx context.Context, invoiceID uint64, paidCents int64, paidAt time.Time) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, markBillingInvoicePaidSQL,
		paidCents, paidAt, invoiceID)
	if err != nil {
		return fmt.Errorf("adapter: 账单 %d 置为已付失败: %w", invoiceID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取账单 %d 更新行数失败: %w", invoiceID, err)
	}
	if affected == 0 {
		return fmt.Errorf("adapter: 账单 %d 不在 unpaid 状态（已被并发推进），拒绝落账", invoiceID)
	}
	// **同步推进订单状态**（BIL-ORDER-2）：账单是资金真源，订单是购买契约。
	// 只推进账单会让订单永久停在 pending、paid_cents 恒为 0，
	// 管理端订单列表与账单状态长期不一致，按订单聚合的对账全部失真。
	//
	// 放在同一事务里（调用方经 billingConn 传入事务）：
	// 账单已付与订单已付必须同生共死，否则又造出一个「账单 paid、订单 pending」
	// 的中间态。CAS 条件 `status='pending'` 保证不会把已退款订单改回已付。
	if err := markOrderPaidByInvoice(ctx, billingConn(ctx, r.db), invoiceID, paidAt); err != nil {
		return err
	}
	return nil
}

// markOrderPaidByInvoice 把账单所属订单推进到 paid 并同步已付快照。
//
// 账单 `order_id` 可空（手工账单/补差账单可能不挂订单），此时 UPDATE 的 JOIN
// 匹配不到行，自然无副作用。重复调用保持幂等：条件 `status='pending'` 只对
// 未付订单生效，已被并发推进的行受影响 0 行不算错误（另一路径已推进到位）。
func markOrderPaidByInvoice(ctx context.Context, conn billingQuerier, invoiceID uint64, paidAt time.Time) error {
	res, err := conn.ExecContext(ctx, markOrderPaidByInvoiceSQL, paidAt, invoiceID)
	if err != nil {
		return fmt.Errorf("adapter: 账单 %d 推进所属订单失败: %w", invoiceID, err)
	}
	if _, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("adapter: 读取账单 %d 的订单推进行数失败: %w", invoiceID, err)
	}
	return nil
}

// markOrderPaidByInvoiceSQL 用账单反查订单并推进状态。
//
// `paid_cents` 从**该订单全部已付账单**重新聚合，而不是加本次金额：
// 一个订单可能有多张账单（首付 + 补差），订单上的同名列只是展示快照，
// 聚合口径必须与资金真源（账单）一致，否则按订单聚合的对账会漂移。
//
// 条件 `i.status='paid'`：只有刚刚被置为已付的账单才能触发订单推进。
// 条件 `o.status='pending'`：已 cancelled/refunded 的订单不能被一笔迟到支付改回 paid。
const markOrderPaidByInvoiceSQL = `
UPDATE billing_orders o
JOIN billing_invoices i ON i.order_id = o.id
SET o.status = 'paid',
    o.paid_cents = (
      SELECT COALESCE(SUM(p.paid_cents), 0) FROM billing_invoices p WHERE p.order_id = o.id
    ),
    o.paid_at = ?,
    o.updated_at = UTC_TIMESTAMP(3)
WHERE i.id = ? AND i.status = 'paid' AND o.status = 'pending'`

// GetForUpdate 行锁读账单（`billing.InvoiceFreshReader`）。
//
// **必须在事务内调用**：`SELECT … FOR UPDATE` 的行锁只在事务结束时释放。
// 若在 autocommit 下调用，锁在语句结束即释放，`ActivateService`
// 「重读 → 开通」的保护就是空的——因此这里显式检查事务作用域，
// 而不是寄望调用方记得。
func (r *BillingInvoiceRepo) GetForUpdate(ctx context.Context, invoiceID uint64) (*billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	if scopeFrom(ctx) == nil {
		// 不静默降级成普通读：那会让「已退款却仍开通」的窗口重新出现。
		return nil, errors.New("adapter: GetForUpdate 必须在事务内调用（当前无事务作用域）")
	}
	var row billingInvoiceRow
	if err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getBillingInvoiceForUpdateSQL, invoiceID)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("adapter: 行锁读取账单 %d 失败: %w", invoiceID, err)
	}
	return toBillingInvoice(&row)
}

// queryInvoices 执行一条返回完整列集的账单查询并统一扫描。
func (r *BillingInvoiceRepo) queryInvoices(ctx context.Context, query string, args ...any) ([]billing.Invoice, error) {
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询账单失败: %w", err)
	}
	defer rows.Close()

	out := make([]billing.Invoice, 0)
	for rows.Next() {
		var row billingInvoiceRow
		if serr := row.scan(rows); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描账单行失败: %w", serr)
		}
		inv, cerr := toBillingInvoice(&row)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, *inv)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历账单结果集失败: %w", rerr)
	}
	return out, nil
}

// Insert 写入账单并回填自增 ID。
//
// 写库前显式校验 ck_refund_state 的双向一致性（flag ⇔ state 非 none）：
// 直接交给 DB 会得到一条只有 SQLSTATE 的 3819，定位成本远高于这里的一句说明。
func (r *BillingInvoiceRepo) Insert(ctx context.Context, inv *billing.Invoice) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	if inv == nil {
		return 0, errors.New("adapter: 账单不能为 nil")
	}
	state := inv.RequiresRefundState
	if state == "" {
		// 未打标的账单在 schema 里的默认值就是 'none'（NOT NULL DEFAULT 'none'）。
		state = billing.RefundStateNone
	}
	if !state.Valid() {
		return 0, fmt.Errorf("adapter: 账单的 requires_refund_state %q 非法", state)
	}
	// ck_refund_state：state='none' ⇔ flag=0，二者必须同向。
	if (state == billing.RefundStateNone) != !inv.RequiresRefund {
		return 0, fmt.Errorf(
			"adapter: 账单 %s 的 requires_refund=%t 与 state=%q 不一致（ck_refund_state 要求同向）",
			inv.InvoiceNo, inv.RequiresRefund, state)
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertBillingInvoiceSQL,
		inv.InvoiceNo,
		inv.UserID,
		nullU64Arg(inv.OrderID),
		nullU64Arg(inv.OriginInvoiceID),
		nullU64Arg(inv.ProductID),
		inv.Type,
		string(inv.Status),
		inv.Currency,
		nullStringArg(billingOptionalString(inv.BillingCycle)),
		inv.Quantity,
		inv.AmountCents,
		inv.DiscountCents,
		inv.MemberDiscountCents,
		inv.PayableCents,
		inv.PaidCents,
		inv.RefundCents,
		nullTimeArg(inv.DueAt),
		nullTimeArg(inv.PaidAt),
		nullTimeArg(inv.CancelledAt),
		boolToUint8(inv.FulfillmentPending),
		boolToUint8(inv.RequiresRefund),
		string(state),
		inv.CreatedAt,
		inv.UpdatedAt,
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, fmt.Errorf("adapter: 账单号 %s 已存在（唯一键冲突）: %w", inv.InvoiceNo, err)
		}
		return 0, fmt.Errorf("adapter: 插入账单失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取账单自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入账单后得到非法自增 ID %d", id)
	}
	inv.ID = uint64(id)
	return inv.ID, nil
}

// toBillingInvoice 把行转成域模型。
func toBillingInvoice(row *billingInvoiceRow) (*billing.Invoice, error) {
	orderID, err := nullUint64(row.OrderID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 账单 %d 的 order_id 非法: %w", row.ID, err)
	}
	originID, err := nullUint64(row.OriginInvoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 账单 %d 的 origin_invoice_id 非法: %w", row.ID, err)
	}
	productID, err := nullUint64(row.ProductID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 账单 %d 的 product_id 非法: %w", row.ID, err)
	}
	return &billing.Invoice{
		ID:                  row.ID,
		InvoiceNo:           row.InvoiceNo,
		UserID:              row.UserID,
		OrderID:             orderID,
		OriginInvoiceID:     originID,
		ProductID:           productID,
		Type:                row.Type,
		Status:              billing.InvoiceStatus(row.Status),
		Currency:            row.Currency,
		BillingCycle:        billingCycleString(row.BillingCycle),
		Quantity:            row.Quantity,
		AmountCents:         row.AmountCents,
		DiscountCents:       row.DiscountCents,
		MemberDiscountCents: row.MemberDiscountCents,
		PayableCents:        row.PayableCents,
		PaidCents:           row.PaidCents,
		RefundCents:         row.RefundCents,
		DueAt:               nullTimePtr(row.DueAt),
		PaidAt:              nullTimePtr(row.PaidAt),
		CancelledAt:         nullTimePtr(row.CancelledAt),
		FulfillmentPending:  row.FulfillmentPending,
		RequiresRefund:      row.RequiresRefund,
		RequiresRefundState: billing.RequiresRefundState(row.RequiresRefundState),
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 支付
// ─────────────────────────────────────────────────────────────

// BillingPaymentRepo 把 `dbgen.Queries` 适配成 `billing.PaymentRepository`。
type BillingPaymentRepo struct {
	db *sql.DB
}

// NewBillingPaymentRepo 构造支付适配器；nil DB 直接拒绝（fail-closed）。
func NewBillingPaymentRepo(db *sql.DB) (*BillingPaymentRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingPaymentRepo{db: db}, nil
}

// 编译期断言。
var _ billing.PaymentRepository = (*BillingPaymentRepo)(nil)

// billingPaymentColumns 是支付记录的完整列集（详情与按账单列表共用）。
//
// payment_no 是**对外可检索的支付单号**（spec 的 `Payment.payment_no` 必填），
// 必须随行读回：早期列集没有它，查询端点只能返回主键，客户端无法对账（BIL-PAY-1）。
//
// payment_type 是**通道**快照（域模型的 Channel），gateway_key 是网关标识
// （域模型的 GatewayKey）。两列必须分开读：库里 gateway_key 可能是
// `alipay_f2f` 这类插件标识，把它当成 Channel 会让
// `IsRealGateway()` 判假，读回来的支付记录就无法再参与支付流程。
const billingPaymentColumns = `
  id, payment_no, user_id, invoice_id, gateway_key, payment_type, amount_cents, currency,
  status, gateway_trade_no, paid_at, created_at`

// billingPaymentRow 是支付行的原始形状。
type billingPaymentRow struct {
	ID             uint64
	PaymentNo      sql.NullString
	UserID         uint64
	InvoiceID      sql.NullInt64
	GatewayKey     sql.NullString
	PaymentType    string
	AmountCents    int64
	Currency       string
	Status         string
	GatewayTradeNo sql.NullString
	PaidAt         sql.NullTime
	CreatedAt      time.Time
}

// scan 按 billingPaymentColumns 的列顺序填充。
func (r *billingPaymentRow) scan(s billingScanner) error {
	return s.Scan(&r.ID, &r.PaymentNo, &r.UserID, &r.InvoiceID, &r.GatewayKey, &r.PaymentType,
		&r.AmountCents, &r.Currency, &r.Status, &r.GatewayTradeNo, &r.PaidAt,
		&r.CreatedAt)
}

// Insert 写入支付记录并回填自增 ID。
//
// # 为什么 payment_no 在适配器生成
//
// `billing_payments.payment_no` 是 NOT NULL + 唯一键，适配器在下单时生成它；
// 域模型 `billing.Payment.PaymentNo` 用于**读回**（查询端点必须返回 spec 的
// 必填字段 `payment_no`）。生成后不回填并不是缺陷——调用方拿到的支付单会
// 按 ID 重新读一次并带上真实单号。
//
// # 状态映射
//
// 域模型有 `failed`，而 `ck_payment_status` 只接受
// pending/succeeded/cancelled/refunded（旧库 0/1/4/5 的归一结果）。
// 写入时把 `failed` 映射为 `cancelled`，读取时反向映射，保证域模型看不到
// 库里不存在的枚举值。
func (r *BillingPaymentRepo) Insert(ctx context.Context, p *billing.Payment) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	if p == nil {
		return 0, errors.New("adapter: 支付记录不能为 nil")
	}
	if err := p.ValidateForInsert(); err != nil {
		// 域层通常已经校验过；这里再挡一次是为了让「直连适配器」的调用方
		// 也拿得到 C-BIL-003 的业务错误，而不是 DB 的 CHECK 失败。
		return 0, err
	}
	paymentNo, err := newBillingPaymentNo()
	if err != nil {
		return 0, err
	}
	status, err := billingPaymentStatusToDB(p.Status)
	if err != nil {
		return 0, err
	}
	var invoiceArg any
	if p.InvoiceID != 0 {
		invoiceArg = p.InvoiceID
	}
	// gateway_key 是网关标识，payment_type 是通道快照——两者在域模型里是
	// 不同字段（Payment.Channel 与 Payment.GatewayKey）。GatewayKey 为空时
	// 退回通道名，与入参归一（PaymentService.gatewayKeyFor）的口径一致。
	gatewayKey := p.GatewayKey
	if gatewayKey == "" {
		gatewayKey = string(p.Channel)
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertBillingPaymentSQL,
		paymentNo,
		paymentNo, // out_trade_no：给网关的我方单号，与 payment_no 同值（回调据此反查）
		p.UserID,
		invoiceArg,
		gatewayKey,
		string(p.Channel),
		p.AmountCents,
		p.Currency,
		status,
		nullStringArg(billingOptionalString(p.GatewayTradeNo)),
		nullTimeArg(p.PaidAt),
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, fmt.Errorf("adapter: 支付单号冲突或网关流水号已存在: %w", err)
		}
		return 0, fmt.Errorf("adapter: 插入支付记录失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取支付自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入支付记录后得到非法自增 ID %d", id)
	}
	p.ID = uint64(id)
	return p.ID, nil
}

// GetByID 按主键读支付记录。
//
// **不存在返回 (nil, nil)**：`billing.PaymentRepository` 的契约如此
// （见 `PaymentService.QueryStatus`——它把 nil 当成「记录不存在」并转成
// 业务错误码）。返回哨兵错误会让服务层把「不存在」当成存储故障报 500。
func (r *BillingPaymentRepo) GetByID(ctx context.Context, id uint64) (*billing.Payment, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	var row billingPaymentRow
	if err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getBillingPaymentSQL, id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil // 契约：不存在返回 (nil, nil)，由服务层转业务错误码
		}
		return nil, fmt.Errorf("adapter: 读取支付记录 %d 失败: %w", id, err)
	}
	return toBillingPayment(&row)
}

// GetByOutTradeNoForUpdate 按 out_trade_no 行锁读支付单（回调入账用）。
//
// 必须在事务内调用：与账单的行锁读、MarkSucceeded、MarkPaid 构成同一原子单元。
func (r *BillingPaymentRepo) GetByOutTradeNoForUpdate(ctx context.Context, outTradeNo string) (*billing.Payment, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	if scopeFrom(ctx) == nil {
		return nil, errors.New("adapter: GetByOutTradeNoForUpdate 必须在事务内调用")
	}
	var row billingPaymentRow
	err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx,
		`SELECT `+billingPaymentColumns+` FROM billing_payments WHERE out_trade_no = ? FOR UPDATE`,
		outTradeNo))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 按 out_trade_no 读取支付单 %q 失败: %w", outTradeNo, err)
	}
	return toBillingPayment(&row)
}

// MarkSucceeded 把 pending 支付单推进为 succeeded（CAS）。
func (r *BillingPaymentRepo) MarkSucceeded(ctx context.Context, id uint64, gatewayTradeNo string, paidAt time.Time) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, `
UPDATE billing_payments
SET status = 'succeeded', gateway_trade_no = ?, paid_at = ?, updated_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status = 'pending'`,
		nullStringArg(billingOptionalString(gatewayTradeNo)), paidAt, id)
	if err != nil {
		return fmt.Errorf("adapter: 支付单 %d 置为成功失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取支付单 %d 更新行数失败: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("adapter: 支付单 %d 不在 pending 状态（已被并发推进），拒绝重复入账", id)
	}
	return nil
}

// ListByInvoice 返回某账单的全部支付记录（主键升序：按发起顺序）。
func (r *BillingPaymentRepo) ListByInvoice(ctx context.Context, invoiceID uint64) ([]billing.Payment, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listBillingPaymentsByInvoiceSQL, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询账单 %d 的支付记录失败: %w", invoiceID, err)
	}
	defer rows.Close()

	out := make([]billing.Payment, 0)
	for rows.Next() {
		var row billingPaymentRow
		if serr := row.scan(rows); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描支付行失败: %w", serr)
		}
		p, cerr := toBillingPayment(&row)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, *p)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历支付结果集失败: %w", rerr)
	}
	return out, nil
}

// SumSucceededForInvoice 返回某账单已成功支付的累计金额（分）。
//
// 用 COALESCE 而不是在 Go 里判 NULL：聚合无行时 MySQL 返回 NULL，
// 这一步翻译成 0 属于 SQL 语义的一部分，放到 Go 里会让调用方误以为要判空。
func (r *BillingPaymentRepo) SumSucceededForInvoice(ctx context.Context, invoiceID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	var total int64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, sumSucceededBillingPaymentsSQL, invoiceID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计账单 %d 已支付金额失败: %w", invoiceID, err)
	}
	return total, nil
}

// CancelPending 把仍为 pending 的付款单作废为 cancelled（CAS）。
func (r *BillingPaymentRepo) CancelPending(ctx context.Context, id uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, cancelBillingPaymentSQL, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 作废付款单 %d 失败: %w", id, err)
	}
	n, aerr := res.RowsAffected()
	if aerr != nil {
		return 0, fmt.Errorf("adapter: 读作废付款单影响行数失败: %w", aerr)
	}
	return n, nil
}

// toBillingPayment 把行转成域模型。
func toBillingPayment(row *billingPaymentRow) (*billing.Payment, error) {
	invoiceID, err := nullUint64(row.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 支付 %d 的 invoice_id 非法: %w", row.ID, err)
	}
	var invoiceRef uint64
	if invoiceID != nil {
		invoiceRef = *invoiceID
	}
	status, err := billingPaymentStatusFromDB(row.Status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 支付 %d 的状态无法映射: %w", row.ID, err)
	}
	// 旧数据可能 payment_type 为空字符串（列默认 ''）：退回 gateway_key，
	// 仍为空则保持空串，由域层按「非真实网关」拒绝——不在这里猜一个通道。
	channel := row.PaymentType
	if channel == "" {
		channel = billingStringOrEmpty(row.GatewayKey)
	}
	return &billing.Payment{
		ID:             row.ID,
		PaymentNo:      billingStringOrEmpty(row.PaymentNo),
		InvoiceID:      invoiceRef,
		UserID:         row.UserID,
		Channel:        billing.PaymentChannel(channel),
		Status:         status,
		AmountCents:    row.AmountCents,
		Currency:       row.Currency,
		GatewayTradeNo: billingStringOrEmpty(row.GatewayTradeNo),
		GatewayKey:     billingStringOrEmpty(row.GatewayKey),
		PaidAt:         nullTimePtr(row.PaidAt),
		CreatedAt:      row.CreatedAt,
	}, nil
}

// billingPaymentStatusToDB 把域状态翻译成库内枚举。
//
// `failed` 与 `cancelled` 都映射到库内的 `cancelled`：
// 库内枚举只有 pending/succeeded/cancelled/refunded（`ck_payment_status`），
// 域模型保留 `failed` 表达「支付失败」，`PaymentCancelled` 表达「主动/超时关闭」。
// 两者在库里同义（旧库 4 = cancelled），读回时统一映射为 `PaymentFailed`
// （见 `billingPaymentStatusFromDB`）——**单向收敛，不做双向往返**。
func billingPaymentStatusToDB(s billing.PaymentStatus) (string, error) {
	switch s {
	case billing.PaymentPending:
		return "pending", nil
	case billing.PaymentSucceeded:
		return "succeeded", nil
	case billing.PaymentFailed, billing.PaymentCancelled:
		// 库里没有 failed（旧库 4 = cancelled）；保持单一映射方向。
		return "cancelled", nil
	case billing.PaymentRefunded:
		return "refunded", nil
	default:
		return "", fmt.Errorf("adapter: 未知的支付状态 %q", s)
	}
}

// billingPaymentStatusFromDB 把库内枚举翻译回域状态。
func billingPaymentStatusFromDB(s string) (billing.PaymentStatus, error) {
	switch s {
	case "pending":
		return billing.PaymentPending, nil
	case "succeeded":
		return billing.PaymentSucceeded, nil
	case "cancelled":
		return billing.PaymentFailed, nil
	case "refunded":
		return billing.PaymentRefunded, nil
	default:
		return "", fmt.Errorf("adapter: 未知的库内支付状态 %q", s)
	}
}

// newBillingPaymentNo 生成支付单号（`PY` + UTC 时间 + 64 位随机十六进制）。
//
// 长度 2+14+16 = 32，落在 VARCHAR(40) 内。随机段用 crypto/rand：
// 支付单号可被用于对账检索，不应可枚举。
func newBillingPaymentNo() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("adapter: 生成支付单号失败（熵源不可用）: %w", err)
	}
	return "PY" + time.Now().UTC().Format("20060102150405") + hex.EncodeToString(b[:]), nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// billingOptionalString 把「空串」视为「无值」（写 NULL）。
//
// 订单/账单的可空文本列里，空串与 NULL 在业务上等价（都是「没有这个值」），
// 统一写 NULL 让读取侧只需处理一种「无值」形态。
func billingOptionalString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// billingCycleString 把可空计费周期转成字符串（NULL → ""）。
func billingCycleString(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}

// billingStringOrEmpty 把可空文本转成字符串（NULL → ""）。
func billingStringOrEmpty(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}

// ─────────────────────────────────────────────────────────────
// SQL
// ─────────────────────────────────────────────────────────────

const countBillingOrdersByUserSQL = `
SELECT COUNT(*) FROM billing_orders WHERE user_id = ?`

const countBillingInvoicesByUserSQL = `
SELECT COUNT(*) FROM billing_invoices WHERE user_id = ?`

// getBillingInvoiceForUpdateSQL 与 getBillingInvoiceSQL 列集完全相同，只多一个
// FOR UPDATE：两者分开是为了让「谁在加锁」在 SQL 文本上一眼可见。
const getBillingInvoiceForUpdateSQL = `
SELECT ` + billingInvoiceColumns + `
FROM billing_invoices
WHERE id = ?
FOR UPDATE`

// markBillingInvoicePaidSQL 的 CAS 条件（status = 'unpaid'）不可放宽：
// 它是「并发余额支付只落一次账」的最后一道防线。
const markBillingInvoicePaidSQL = `
UPDATE billing_invoices
SET paid_cents = ?, paid_at = ?, status = 'paid'
WHERE id = ? AND status = 'unpaid'`

const getBillingOrderSQL = `
SELECT ` + billingOrderColumns + `
FROM billing_orders
WHERE id = ?`

// billingListOrderBy 按白名单拼 ORDER BY 片段（订单/账单列表共用）。
//
// 只接受 created_at / id 两个字段与方向；未知字段回落到默认 id，**绝不**把
// 原始输入拼进 SQL（杜绝注入）。
func billingListOrderBy(sortField string, desc bool) string {
	col := "id"
	if sortField == "created_at" {
		col = "created_at"
	}
	dir := "DESC"
	if !desc {
		dir = "ASC"
	}
	return " ORDER BY " + col + " " + dir
}

func listBillingOrdersByUserSQL(sortField string, desc bool) string {
	return `SELECT ` + billingOrderColumns + `
FROM billing_orders
WHERE user_id = ?` + billingListOrderBy(sortField, desc) + `
LIMIT ? OFFSET ?`
}

// insertBillingOrderSQL 写入订单，**product_snapshot 由域模型搬运**。
//
// 早期版本硬编码 `'{}'`，而 `billing.Order` 没有快照字段——下单校验「快照非空」
// 之后快照从未落库，历史订单无法还原当时价格与配置（审计 BIL-ORDER-1）。
// 现在快照随 Order 传入；域层已校验非空，这里再做一次兜底（空切片会让 JSON 列报错）。
const insertBillingOrderSQL = `
INSERT INTO billing_orders (
  order_no, user_id, product_id, product_snapshot, type, status, currency,
  amount_cents, discount_cents, member_discount_cents, paid_cents, refund_cents,
  billing_cycle, quantity, service_id, paid_at, refunded_at, cancelled_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const getBillingInvoiceSQL = `
SELECT ` + billingInvoiceColumns + `
FROM billing_invoices
WHERE id = ?`

func listBillingInvoicesByUserSQL(sortField string, desc bool) string {
	return `SELECT ` + billingInvoiceColumns + `
FROM billing_invoices
WHERE user_id = ?` + billingListOrderBy(sortField, desc) + `
LIMIT ? OFFSET ?`
}

const listBillingInvoicesByOrderSQL = `
SELECT ` + billingInvoiceColumns + `
FROM billing_invoices
WHERE order_id = ?
ORDER BY id`

// listBillingInvoicesRequiringRefundSQL 的筛选条件写死为 state='flagged'：
// 域契约要求按 state 而非 flag 筛（flag 永不复位）。
const listBillingInvoicesRequiringRefundSQL = `
SELECT ` + billingInvoiceColumns + `
FROM billing_invoices
WHERE requires_refund_state = 'flagged'
ORDER BY requires_refund_at ASC
LIMIT ?`

const insertBillingInvoiceSQL = `
INSERT INTO billing_invoices (
  invoice_no, user_id, order_id, origin_invoice_id, product_id,
  type, status, currency, billing_cycle, quantity,
  amount_cents, discount_cents, member_discount_cents,
  payable_cents, paid_cents, refund_cents,
  due_at, paid_at, cancelled_at,
  fulfillment_pending, requires_refund, requires_refund_state,
  created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const getBillingPaymentSQL = `
SELECT ` + billingPaymentColumns + `
FROM billing_payments
WHERE id = ?`

const listBillingPaymentsByInvoiceSQL = `
SELECT ` + billingPaymentColumns + `
FROM billing_payments
WHERE invoice_id = ?
ORDER BY id`

const sumSucceededBillingPaymentsSQL = `
SELECT COALESCE(SUM(amount_cents), 0)
FROM billing_payments
WHERE invoice_id = ? AND status = 'succeeded'`

// cancelBillingPaymentSQL 作废仍为 pending 的付款单（CAS）。
//
// 库内 status 闭集是 pending/succeeded/cancelled/refunded（无 failed）：
// 预下单失败 = 网关单没建成，语义是「取消」。WHERE 带 status='pending'
// 防止把已成功的支付误作废（ADP-MIX-ORPHAN-02）。
const cancelBillingPaymentSQL = `
UPDATE billing_payments SET status = 'cancelled' WHERE id = ? AND status = 'pending'`

// insertBillingPaymentSQL 不写 created_at（DB 时钟决定）。
//
// out_trade_no 与 payment_no 同值：回调只能从网关拿回我们下单时给的
// out_trade_no，不落这一列等于把「回调 → 本地支付单」的索引键丢掉
// （唯一键 uk_out_trade_no 允许 NULL，但入账路径必须有值）。
const insertBillingPaymentSQL = `
INSERT INTO billing_payments (
  payment_no, out_trade_no, user_id, invoice_id, gateway_key, payment_type,
  amount_cents, currency, status, gateway_trade_no, paid_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
