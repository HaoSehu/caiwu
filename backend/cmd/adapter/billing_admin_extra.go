package adapter

// 管理端计费补全的仓储适配器（`billing.Admin*Repository`）。
//
// # 对应关系
//
//	BillingAdminExtraRepo  → billing.AdminOrderRepository
//	                       → billing.AdminInvoiceRepository
//	                       → billing.AdminReversalRepository
//	IdentityUserBriefRepo  → billing.UserBriefReader
//
// 三个接口放在同一个类型上：它们都只读/写 billing 与 finance 的既有表，
// 拆成三个类型会逼装配层传三次同一个 `*sql.DB`，而方法名无冲突。
//
// # 为什么手写 SQL 而不是 sqlc
//
// 管理端列表的筛选是**组合式**的（status × type × user_id × q × 时间区间 ×
// requires_refund_state），sqlc 表达不了「按需拼接 WHERE 片段」——
// 常见做法是为每种组合生成一条查询，组合爆炸。`db/queries/billing/admin_extra.sql`
// 里登记了本文件使用的全部语句（供 sqlc 生成同名函数），而适配器在动态筛选
// 场景下用参数化拼接：**片段是固定字符串常量，用户输入一律走占位符**，
// 排序字段经白名单 switch 转换（绝不把字符串拼进 ORDER BY）。
//
// # 跨域读取
//
// 两处必须读别的域的表，都在装配层完成（`internal/**` 不得跨域 import）：
//
//  1. `identity_users`：列表要展示账号、`q` 要能按账号搜；
//  2. `finance_refunds`：账单详情要展示退款单；
//  3. `provisioning_service_provision_attempts`：账单详情要展示开通状态。
//
// 三处都是**只读投影**，与 `ServiceConsoleRepo` 读 `identity_users`、
// `RefundSettlementAdapter` 写 `finance_refunds` 的口径一致：
// 只做形状转换，不做业务裁决。
//
// # 事务
//
// 红字冲正必须「原单行锁 → 复核 → 同原单红字复查 → 写入」原子完成，
// 因此 `InsertManualReversal` 经注入的 `billing.TxRunner` 开事务；
// 其余读路径与单条 CAS 更新走 `billingConn`（有事务作用域时自动加入）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/billing"
)

// errAdminExtraRepoNotReady 是零值适配器被调用时的错误。
var errAdminExtraRepoNotReady = errors.New(
	"adapter: 管理端计费补全仓储未初始化（请用 NewBillingAdminExtraRepo 构造）")

// BillingAdminExtraRepo 实现管理端**订单**查询（`billing.AdminOrderRepository`）。
//
// 账单侧见 `BillingAdminInvoiceExtraRepo`：Go 不允许同名方法重载，而两个接口
// 的 `ListAdmin` / `CountAdmin` / `GetAdmin` 同名不同参（订单 vs 账单），
// 因此必须拆成两个类型。它们**共用一个 `*sql.DB` 与 TxRunner**，
// 装配层两次构造即可。
type BillingAdminExtraRepo struct {
	db *sql.DB
	tx billing.TxRunner
}

// NewBillingAdminExtraRepo 构造订单侧适配器。
//
// tx **不得为 nil**：订单侧本身不写，但两个类型共用同一份构造参数；
// 且未来若订单侧增加写能力，缺 TxRunner 会在启动期而不是运行期暴露。
func NewBillingAdminExtraRepo(db *sql.DB, tx billing.TxRunner) (*BillingAdminExtraRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	if tx == nil {
		return nil, errors.New("adapter: billing.TxRunner 不能为 nil")
	}
	return &BillingAdminExtraRepo{db: db, tx: tx}, nil
}

// BillingAdminInvoiceExtraRepo 实现管理端**账单**查询、红字冲正与标记清除。
//
// 同时满足 `billing.AdminInvoiceRepository` 与 `billing.AdminReversalRepository`。
type BillingAdminInvoiceExtraRepo struct {
	db *sql.DB
	tx billing.TxRunner
}

// NewBillingAdminInvoiceExtraRepo 构造账单侧适配器。
//
// tx **不得为 nil**：红字冲正需要「行锁 + 写入」同事务，缺了它行锁在语句
// 结束即释放，两个运营同时冲正同一张账单会各自通过复查并各写一张红字。
func NewBillingAdminInvoiceExtraRepo(db *sql.DB, tx billing.TxRunner) (*BillingAdminInvoiceExtraRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	if tx == nil {
		return nil, errors.New("adapter: billing.TxRunner 不能为 nil（冲正必须与行锁同事务）")
	}
	return &BillingAdminInvoiceExtraRepo{db: db, tx: tx}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ billing.AdminOrderRepository    = (*BillingAdminExtraRepo)(nil)
	_ billing.AdminInvoiceRepository  = (*BillingAdminInvoiceExtraRepo)(nil)
	_ billing.AdminReversalRepository = (*BillingAdminInvoiceExtraRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 列集与行形状
// ─────────────────────────────────────────────────────────────

// adminOrderColumns 是管理端订单的完整列集（详情与列表共用）。
//
// **比 `billingOrderColumns` 多一列 `remark`**：域模型 `billing.Order` 不携带
// 该列，而 AdminOrder 契约要求返回它。两处各自维护列集是刻意的——
// 让「管理端多看了什么」在代码里一眼可见。
const adminOrderColumns = `
  o.id, o.order_no, o.user_id, o.product_id, o.type, o.status, o.currency,
  o.amount_cents, o.discount_cents, o.member_discount_cents,
  o.paid_cents, o.refund_cents, o.billing_cycle, o.quantity,
  o.product_snapshot,
  o.service_id, o.paid_at, o.refunded_at, o.cancelled_at, o.created_at,
  o.remark`

// adminOrderRow 是订单行的原始形状。
//
// 复用 `billingOrderRow` 的字段顺序会引入"少扫一列"的风险，
// 因此管理端独立一份，扫描顺序与 adminOrderColumns 严格对应。
type adminOrderRow struct {
	Order  billingOrderRow
	Remark sql.NullString
}

// scan 按 adminOrderColumns 的顺序扫描。
//
// 前 20 列与 billingOrderRow 完全一致（复用它的 scan 需要拆开传参，
// 因此这里显式列出——列序漂移会被 sqlmock 用例当场抓住）。
func (r *adminOrderRow) scan(s billingScanner) error {
	o := &r.Order
	return s.Scan(
		&o.ID, &o.OrderNo, &o.UserID, &o.ProductID, &o.Type, &o.Status, &o.Currency,
		&o.AmountCents, &o.DiscountCents, &o.MemberDiscountCents,
		&o.PaidCents, &o.RefundCents, &o.BillingCycle, &o.Quantity,
		&o.ProductSnapshot,
		&o.ServiceID, &o.PaidAt, &o.RefundedAt, &o.CancelledAt, &o.CreatedAt,
		&r.Remark,
	)
}

// adminInvoiceColumns 是管理端账单的完整列集。
//
// **比 `billingInvoiceColumns` 多两列**：`service_id`（推导开通状态、红字挂回
// 实例账单页签）与 `requires_refund_note`（运营处理依据，AdminInvoice 的
// `requires_refund_reason`）。
const adminInvoiceColumns = `
  i.id, i.invoice_no, i.user_id, i.order_id, i.origin_invoice_id, i.product_id,
  i.type, i.status, i.currency, i.billing_cycle, i.quantity,
  i.amount_cents, i.discount_cents, i.member_discount_cents,
  i.payable_cents, i.paid_cents, i.refund_cents,
  i.due_at, i.paid_at, i.cancelled_at,
  i.fulfillment_pending, i.requires_refund, i.requires_refund_state,
  i.created_at, i.updated_at,
  i.service_id, i.requires_refund_note`

// adminInvoiceRow 是账单行的原始形状。
type adminInvoiceRow struct {
	Invoice    billingInvoiceRow
	ServiceID  sql.NullInt64
	RefundNote sql.NullString
}

// scan 按 adminInvoiceColumns 的顺序扫描。
func (r *adminInvoiceRow) scan(s billingScanner) error {
	i := &r.Invoice
	return s.Scan(
		&i.ID, &i.InvoiceNo, &i.UserID, &i.OrderID, &i.OriginInvoiceID, &i.ProductID,
		&i.Type, &i.Status, &i.Currency, &i.BillingCycle, &i.Quantity,
		&i.AmountCents, &i.DiscountCents, &i.MemberDiscountCents,
		&i.PayableCents, &i.PaidCents, &i.RefundCents,
		&i.DueAt, &i.PaidAt, &i.CancelledAt,
		&i.FulfillmentPending, &i.RequiresRefund, &i.RequiresRefundState,
		&i.CreatedAt, &i.UpdatedAt,
		&r.ServiceID, &r.RefundNote,
	)
}

// toAdminOrderRecord 把行转成管理端订单记录。
func toAdminOrderRecord(row *adminOrderRow) (*billing.AdminOrderRecord, error) {
	o, err := toBillingOrder(&row.Order)
	if err != nil {
		return nil, err
	}
	return &billing.AdminOrderRecord{
		Order:  *o,
		Remark: billingStringOrEmpty(row.Remark),
	}, nil
}

// toAdminInvoiceRecord 把行转成管理端账单记录。
func toAdminInvoiceRecord(row *adminInvoiceRow) (*billing.AdminInvoiceRecord, error) {
	inv, err := toBillingInvoice(&row.Invoice)
	if err != nil {
		return nil, err
	}
	serviceID, err := nullUint64(row.ServiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 账单 %d 的 service_id 非法: %w", inv.ID, err)
	}
	return &billing.AdminInvoiceRecord{
		Invoice:              *inv,
		ServiceID:            serviceID,
		RequiresRefundReason: billingStringOrEmpty(row.RefundNote),
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 订单查询
// ─────────────────────────────────────────────────────────────

// orderWhere 把筛选条件编译成 WHERE 片段与参数。
//
// **片段是常量，值全部走占位符**——这是唯一的注入防线。
// 返回的片段不带 `WHERE` 关键字（由调用方拼），空条件返回空串。
func orderWhere(f *billing.AdminOrderFilter) (clause string, args []any) {
	conds := make([]string, 0, 8)
	args = make([]any, 0, 8)

	if f.Status != nil {
		conds = append(conds, "o.status = ?")
		args = append(args, string(*f.Status))
	}
	if f.Type != nil {
		conds = append(conds, "o.type = ?")
		args = append(args, *f.Type)
	}
	if f.UserID != nil {
		conds = append(conds, "o.user_id = ?")
		args = append(args, *f.UserID)
	}
	if f.Query != "" {
		// 按订单号或**账号**模糊搜。账号在 identity_users：
		// 子查询而不是 JOIN，避免用户有多行时把订单翻倍。
		conds = append(conds, "(o.order_no LIKE ? OR o.user_id IN (SELECT id FROM identity_users WHERE account LIKE ?))")
		like := "%" + escapeLike(f.Query) + "%"
		args = append(args, like, like)
	}
	if f.CreatedFrom != nil {
		conds = append(conds, "o.created_at >= ?")
		args = append(args, *f.CreatedFrom)
	}
	if f.CreatedTo != nil {
		conds = append(conds, "o.created_at <= ?")
		args = append(args, *f.CreatedTo)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// invoiceWhere 把账单筛选条件编译成 WHERE 片段与参数。
func invoiceWhere(f *billing.AdminInvoiceFilter) (clause string, args []any) {
	conds := make([]string, 0, 8)
	args = make([]any, 0, 8)

	if f.Status != nil {
		conds = append(conds, "i.status = ?")
		args = append(args, string(*f.Status))
	}
	if f.Type != nil {
		conds = append(conds, "i.type = ?")
		args = append(args, *f.Type)
	}
	if f.UserID != nil {
		conds = append(conds, "i.user_id = ?")
		args = append(args, *f.UserID)
	}
	if f.RequiresRefundState != nil {
		conds = append(conds, "i.requires_refund_state = ?")
		args = append(args, string(*f.RequiresRefundState))
	}
	if f.Query != "" {
		conds = append(conds, "(i.invoice_no LIKE ? OR i.user_id IN (SELECT id FROM identity_users WHERE account LIKE ?))")
		like := "%" + escapeLike(f.Query) + "%"
		args = append(args, like, like)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// orderByClause 把排序键翻译成 ORDER BY 片段。
//
// **switch 而不是拼接**：即使上游忘了做白名单校验，这里也只会产出
// 两个固定字符串之一；非法值直接报错。
// alias 是表别名（`o` / `i`），也来自固定字面量，不由用户输入决定。
func orderByClause(alias, sortBy string, desc bool) (string, error) {
	var col string
	switch sortBy {
	case billing.AdminSortByCreatedAt:
		col = "created_at"
	case billing.AdminSortByID:
		col = "id"
	default:
		return "", fmt.Errorf("adapter: 不支持的排序字段 %q", sortBy)
	}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	return " ORDER BY " + alias + "." + col + " " + dir, nil
}

// escapeLike 转义 LIKE 元字符，避免用户输入的 `%`/`_` 变成通配符。
//
// 不转义时搜 `_` 会匹配任意字符，搜 `%` 会匹配全表——功能上"能搜"，
// 但运营会得到一堆不相关结果，且无法搜真实含下划线的单号。
// 用 `!` 作转义符（MySQL 默认 `\` 在模式串里还要再转义一次，容易出错）。
func escapeLike(s string) string {
	replacer := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	return replacer.Replace(s)
}

// ── 管理端列表的共用查询骨架 ──────────────────────────────────────────

// adminListQuery 描述一次管理端列表查询的全部要素。
//
// 字段全部来自**固定字面量或经白名单校验的排序键**：
// `columns` / `table` / `alias` / `where` 由本包的常量构造器产出，
// 用户输入只出现在 `args`（占位符的值）里。
type adminListQuery struct {
	columns  string
	table    string
	alias    string
	where    string
	sortBy   string
	sortDesc bool
	limit    int32
	offset   int32
	args     []any
	label    string
}

// queryAdminRecords 执行管理端列表查询并逐行转换。
//
// 订单与账单两条列表的流程（分页校验 → 拼 SQL → 查 → 扫 → 转）完全一致，
// 各写一遍时「一处忘了校验 limit、另一处忘了 appendLikeEscape」这类漂移
// 不会在编译期暴露。抽成一份让两条列表共享同一份防线。
func queryAdminRecords[R any, V any](
	ctx context.Context,
	db *sql.DB,
	q *adminListQuery,
	adapt func(*R) (*V, error),
) ([]V, error) {
	if q.limit <= 0 {
		return nil, errors.New("adapter: limit 必须大于 0")
	}
	if q.offset < 0 {
		return nil, errors.New("adapter: offset 不能为负")
	}
	orderBy, err := orderByClause(q.alias, q.sortBy, q.sortDesc)
	if err != nil {
		return nil, err
	}
	query := appendLikeEscape(
		"SELECT "+q.columns+" FROM "+q.table+q.where+orderBy+" LIMIT ? OFFSET ?",
		q.where)
	args := append(append([]any{}, q.args...), q.limit, q.offset)

	rows, err := billingConn(ctx, db).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询管理端%s失败: %w", q.label, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]V, 0, q.limit)
	for rows.Next() {
		var row R
		if serr := scanAdminRow(rows, &row); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描管理端%s行失败: %w", q.label, serr)
		}
		rec, cerr := adapt(&row)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历管理端%s结果集失败: %w", q.label, rerr)
	}
	return out, nil
}

// adminRowScanner 是带 scan 方法的管理端行类型（指针接收者）。
type adminRowScanner interface {
	scan(billingScanner) error
}

// scanAdminRow 对实现了 `scan` 的行类型调用其扫描方法。
//
// 用接口而不是把 R 约束成具体类型：订单行与账单行的列集不同，
// 但「把 *sql.Rows 交给行的 scan」这一步是同一件事。
func scanAdminRow[R any](rows *sql.Rows, row *R) error {
	s, ok := any(row).(adminRowScanner)
	if !ok {
		return errors.New("adapter: 行类型未实现 scan")
	}
	return s.scan(rows)
}

// adaptAdminOrderRow 把 `adminOrderRow` 转成管理端订单记录。
func adaptAdminOrderRow(row *adminOrderRow) (*billing.AdminOrderRecord, error) {
	return toAdminOrderRecord(row)
}

// adaptAdminInvoiceRow 把 `adminInvoiceRow` 转成管理端账单记录。
func adaptAdminInvoiceRow(row *adminInvoiceRow) (*billing.AdminInvoiceRecord, error) {
	return toAdminInvoiceRecord(row)
}

// ListAdmin 分页列订单。
func (r *BillingAdminExtraRepo) ListAdmin(ctx context.Context, f *billing.AdminOrderFilter, limit, offset int32) ([]billing.AdminOrderRecord, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if f == nil {
		return nil, errors.New("adapter: 订单筛选条件不能为 nil")
	}
	where, args := orderWhere(f)
	return queryAdminRecords(ctx, r.db, &adminListQuery{
		columns: adminOrderColumns, table: "billing_orders o", alias: "o",
		where: where, sortBy: f.SortBy, sortDesc: f.SortDesc,
		limit: limit, offset: offset, args: args, label: "订单",
	}, adaptAdminOrderRow)
}

// CountAdmin 统计订单数（与 ListAdmin 共用同一份筛选）。
func (r *BillingAdminExtraRepo) CountAdmin(ctx context.Context, f *billing.AdminOrderFilter) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errAdminExtraRepoNotReady
	}
	if f == nil {
		return 0, errors.New("adapter: 订单筛选条件不能为 nil")
	}
	where, args := orderWhere(f)
	query := appendLikeEscape("SELECT COUNT(*) FROM billing_orders o"+where, where)
	var total int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计管理端订单数失败: %w", err)
	}
	return total, nil
}

// GetAdmin 读单张订单。
func (r *BillingAdminExtraRepo) GetAdmin(ctx context.Context, id uint64) (*billing.AdminOrderRecord, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if id == 0 {
		return nil, errors.New("adapter: 订单 ID 不能为 0")
	}
	var row adminOrderRow
	err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getAdminOrderSQL, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrOrderNotFound
		}
		return nil, fmt.Errorf("adapter: 读取管理端订单 %d 失败: %w", id, err)
	}
	return toAdminOrderRecord(&row)
}

// getAdminOrderSQL 是订单详情（列集与列表共用）。
const getAdminOrderSQL = `
SELECT ` + adminOrderColumns + `
FROM billing_orders o
WHERE o.id = ?`

// ─────────────────────────────────────────────────────────────
// 账单查询
// ─────────────────────────────────────────────────────────────

// ListAdmin 分页列账单。
func (r *BillingAdminInvoiceExtraRepo) ListAdmin(ctx context.Context, f *billing.AdminInvoiceFilter, limit, offset int32) ([]billing.AdminInvoiceRecord, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if f == nil {
		return nil, errors.New("adapter: 账单筛选条件不能为 nil")
	}
	where, args := invoiceWhere(f)
	return queryAdminRecords(ctx, r.db, &adminListQuery{
		columns: adminInvoiceColumns, table: "billing_invoices i", alias: "i",
		where: where, sortBy: f.SortBy, sortDesc: f.SortDesc,
		limit: limit, offset: offset, args: args, label: "账单",
	}, adaptAdminInvoiceRow)
}

// CountAdmin 统计账单数。
func (r *BillingAdminInvoiceExtraRepo) CountAdmin(ctx context.Context, f *billing.AdminInvoiceFilter) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errAdminExtraRepoNotReady
	}
	if f == nil {
		return 0, errors.New("adapter: 账单筛选条件不能为 nil")
	}
	where, args := invoiceWhere(f)
	query := appendLikeEscape("SELECT COUNT(*) FROM billing_invoices i"+where, where)
	var total int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计管理端账单数失败: %w", err)
	}
	return total, nil
}

// GetAdmin 读单张账单。
func (r *BillingAdminInvoiceExtraRepo) GetAdmin(ctx context.Context, id uint64) (*billing.AdminInvoiceRecord, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if id == 0 {
		return nil, errors.New("adapter: 账单 ID 不能为 0")
	}
	var row adminInvoiceRow
	err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, getAdminInvoiceSQL, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("adapter: 读取管理端账单 %d 失败: %w", id, err)
	}
	return toAdminInvoiceRecord(&row)
}

// getAdminInvoiceSQL 是账单详情（列集与列表共用）。
const getAdminInvoiceSQL = `
SELECT ` + adminInvoiceColumns + `
FROM billing_invoices i
WHERE i.id = ?`

// ListRefunds 返回账单下的退款单。
//
// 数据源是 `finance_refunds`（退款单的唯一权威表），只读投影。
// **不按 status 过滤**：详情页要让运营看到失败的退款尝试，
// 只列 completed 会把"试过但失败了"隐藏成"从未试过"。
func (r *BillingAdminInvoiceExtraRepo) ListRefunds(ctx context.Context, invoiceID uint64) ([]billing.AdminRefundRecord, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if invoiceID == 0 {
		return nil, errors.New("adapter: 账单 ID 不能为 0")
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listInvoiceRefundsSQL, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询账单 %d 的退款单失败: %w", invoiceID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]billing.AdminRefundRecord, 0)
	for rows.Next() {
		var (
			rec      billing.AdminRefundRecord
			invoice  sql.NullInt64
			createdA sql.NullTime
		)
		if serr := rows.Scan(&rec.ID, &invoice, &rec.AmountCents, &rec.Status,
			&rec.Reason, &createdA); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描退款单行失败: %w", serr)
		}
		if invoice.Valid && invoice.Int64 > 0 {
			rec.InvoiceID = uint64(invoice.Int64)
		}
		if createdA.Valid {
			rec.CreatedAt = createdA.Time
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历退款单结果集失败: %w", rerr)
	}
	return out, nil
}

const listInvoiceRefundsSQL = `
SELECT id, invoice_id, amount_cents, status, reason, created_at
FROM finance_refunds
WHERE invoice_id = ?
ORDER BY id DESC`

// listInvoiceItemsSQL 读账单明细行。
//
// 排序用 `id ASC`（录入顺序）而不是金额：明细的展示顺序应当与下单构成一致，
// 按金额排会让「配置项补贴在商品下面」这类固有结构被打乱。
const listInvoiceItemsSQL = `
SELECT id, item_name, item_type, quantity,
       unit_price_cents, discount_amount_cents, line_amount_cents
FROM billing_invoice_items
WHERE invoice_id = ?
ORDER BY id ASC`

// listInvoicePaymentsSQL 读账单的支付记录。
//
// `ORDER BY id ASC`：支付有先后（部分支付、多次补付），按发生顺序展示
// 才能读出一条资金时间线。`LEFT JOIN` 不需要——只按 invoice_id 过滤。
const listInvoicePaymentsSQL = `
SELECT id, payment_no,
       COALESCE(gateway_key, ''), COALESCE(plugin_key, ''), COALESCE(plugin_name, ''),
       payment_type, COALESCE(option_name, ''),
       amount_cents, status,
       COALESCE(gateway_trade_no, ''), paid_at, created_at
FROM billing_payments
WHERE invoice_id = ?
ORDER BY id ASC`

// ListItems 返回账单明细行。
func (r *BillingAdminInvoiceExtraRepo) ListItems(
	ctx context.Context, invoiceID uint64,
) ([]billing.AdminInvoiceItemRecord, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if invoiceID == 0 {
		return nil, errors.New("adapter: 账单 ID 不能为 0")
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listInvoiceItemsSQL, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询账单 %d 的明细失败: %w", invoiceID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]billing.AdminInvoiceItemRecord, 0)
	for rows.Next() {
		var (
			rec billing.AdminInvoiceItemRecord
			qty uint64
		)
		if serr := rows.Scan(&rec.ID, &rec.ItemName, &rec.ItemType, &qty,
			&rec.UnitPriceCents, &rec.DiscountAmountCents, &rec.LineAmountCents); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描账单明细行失败: %w", serr)
		}
		rec.Quantity = uint32(qty)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历账单明细失败: %w", err)
	}
	return out, nil
}

// ListPayments 返回账单关联的支付记录。
func (r *BillingAdminInvoiceExtraRepo) ListPayments(
	ctx context.Context, invoiceID uint64,
) ([]billing.AdminInvoicePaymentRecord, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if invoiceID == 0 {
		return nil, errors.New("adapter: 账单 ID 不能为 0")
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listInvoicePaymentsSQL, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询账单 %d 的支付记录失败: %w", invoiceID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]billing.AdminInvoicePaymentRecord, 0)
	for rows.Next() {
		var (
			rec     billing.AdminInvoicePaymentRecord
			paidAt  sql.NullTime
			created sql.NullTime
		)
		if serr := rows.Scan(&rec.ID, &rec.PaymentNo,
			&rec.GatewayKey, &rec.PluginKey, &rec.PluginName,
			&rec.PaymentType, &rec.OptionName,
			&rec.AmountCents, &rec.Status,
			&rec.GatewayTradeNo, &paidAt, &created); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描支付记录失败: %w", serr)
		}
		if paidAt.Valid {
			t := paidAt.Time
			rec.PaidAt = &t
		}
		if created.Valid {
			rec.CreatedAt = created.Time
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历支付记录失败: %w", err)
	}
	return out, nil
}

// ProvisionStatuses 批量返回服务实例的最近一次开通尝试结果。
//
// 取「每个 service_id 在 (attempted_at DESC, id DESC) 下的第一条」。
// MySQL 没有窗口函数的兼容性顾虑（8.0 有），但用「全量取回后按 service_id
// 首次出现」更简单：单个详情页最多几十条尝试，列表页按 100 个服务算也在
// 千行量级。为避免全表扫描，WHERE 限定在调用方给的 service_ids 内。
func (r *BillingAdminInvoiceExtraRepo) ProvisionStatuses(ctx context.Context, serviceIDs []uint64) (map[uint64]billing.AdminProvisionStatus, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if len(serviceIDs) == 0 {
		return map[uint64]billing.AdminProvisionStatus{}, nil
	}

	placeholders := make([]string, len(serviceIDs))
	args := make([]any, len(serviceIDs))
	for i, id := range serviceIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := "SELECT service_id, attempt_status FROM provisioning_service_provision_attempts" +
		" WHERE service_id IN (" + strings.Join(placeholders, ",") + ")" +
		" ORDER BY service_id ASC, attempted_at DESC, id DESC"

	rows, err := billingConn(ctx, r.db).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询开通尝试失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[uint64]billing.AdminProvisionStatus, len(serviceIDs))
	for rows.Next() {
		var (
			serviceID sql.NullInt64
			status    sql.NullString
		)
		if serr := rows.Scan(&serviceID, &status); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描开通尝试行失败: %w", serr)
		}
		if !serviceID.Valid || serviceID.Int64 <= 0 {
			continue
		}
		sid := uint64(serviceID.Int64)
		// 每个服务只取第一条（ORDER BY 已把最近的排在最前）。
		if _, ok := out[sid]; ok {
			continue
		}
		out[sid] = provisionStatusFromAttempt(billingStringOrEmpty(status))
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历开通尝试结果集失败: %w", rerr)
	}
	return out, nil
}

// 开通尝试的结果取值（迁移 000012 的列注释：success / failed / recorded）。
const (
	attemptStatusSuccess  = "success"
	attemptStatusFailed   = "failed"
	attemptStatusRecorded = "recorded"
)

// provisionStatusFromAttempt 把 `attempt_status` 翻译成对外的开通状态。
//
// 库里的取值见迁移 000012 的列注释：`success` / `failed` / `recorded`。
// **未知值不猜成 succeeded**：返回 pending（"有动作、结果不明"），
// 猜成功会让运营以为服务已开通。
func provisionStatusFromAttempt(status string) billing.AdminProvisionStatus {
	switch status {
	case attemptStatusSuccess:
		return billing.ProvisionStatusSucceeded
	case attemptStatusFailed:
		return billing.ProvisionStatusFailed
	case attemptStatusRecorded:
		// recorded = 只登记了动作，没有上游结果；按"进行中"处理。
		return billing.ProvisionStatusPending
	default:
		return billing.ProvisionStatusPending
	}
}

// ─────────────────────────────────────────────────────────────
// 红字冲正
// ─────────────────────────────────────────────────────────────

// lockAdminInvoiceSQL 行锁读原账单（冲正复核所需的最小列集）。
const lockAdminInvoiceSQL = `
SELECT id, invoice_no, user_id, service_id, product_id, status, type, currency,
       amount_cents, paid_cents, billing_cycle
FROM billing_invoices
WHERE id = ?
FOR UPDATE`

// findRedLetterSQL 查同原单的有效红字。
//
// 「有效」= type='refund'。库里没有"作废"概念（红字单不可删），
// 因此存在即冲突——同原单至多一张红字。
const findRedLetterSQL = `
SELECT id, invoice_no FROM billing_invoices
WHERE origin_invoice_id = ? AND type = 'refund'
LIMIT 1`

// InsertManualReversal 在**同一事务**内完成行锁、复核与红字写入。
//
// 复核在锁内做（而不是只信服务层的预读）：服务层读快照到写红字之间，
// 原单可能已被退款或已被别人冲正，两处都必须以锁内事实为准。
func (r *BillingAdminInvoiceExtraRepo) InsertManualReversal(ctx context.Context, rev *billing.Invoice, meta *billing.ManualReversalMeta) (*billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errAdminExtraRepoNotReady
	}
	if rev == nil {
		return nil, errors.New("adapter: 红字账单不能为 nil")
	}
	if meta == nil {
		return nil, errors.New("adapter: 冲正依据不能为 nil")
	}
	if rev.OriginInvoiceID == nil || *rev.OriginInvoiceID == 0 {
		return nil, errors.New("adapter: 红字账单必须挂原单（ck_origin_invoice）")
	}
	if rev.Type != billing.InvoiceTypeRedLetter {
		return nil, errors.New("adapter: 红字账单的 type 必须是 refund")
	}
	if rev.PayableCents > 0 || rev.AmountCents > 0 {
		return nil, errors.New("adapter: 红字账单金额必须为负（ck_invoice_amounts）")
	}

	originID := *rev.OriginInvoiceID
	var created *billing.Invoice

	err := r.tx.RunInTx(ctx, func(txCtx context.Context) error {
		// ── 1. 原单行锁 ──
		origin, err := r.lockOrigin(txCtx, originID)
		if err != nil {
			return err
		}

		// ── 2. 锁内复核 ──
		if err := recheckReversible(origin, rev); err != nil {
			return err
		}

		// ── 3. 同原单红字复查 ──
		var existingID uint64
		var existingNo string
		serr := billingConn(txCtx, r.db).QueryRowContext(txCtx, findRedLetterSQL, originID).
			Scan(&existingID, &existingNo)
		switch {
		case serr == nil:
			return billing.ErrRedLetterExists
		case errors.Is(serr, sql.ErrNoRows):
			// 正常路径
		default:
			return fmt.Errorf("adapter: 复查原单 %d 的红字账单失败: %w", originID, serr)
		}

		// ── 4. 写入红字账单 ──
		id, ierr := insertRedLetter(txCtx, billingConn(txCtx, r.db), origin, rev, meta)
		if ierr != nil {
			return ierr
		}
		out := *rev
		out.ID = id
		out.UserID = origin.Invoice.UserID
		created = &out
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// lockedOrigin 是行锁读出的原账单（冲正复核与继承所需的最小字段）。
type lockedOrigin struct {
	Invoice   billing.Invoice
	ServiceID *uint64
	ProductID *uint64
}

// lockOrigin 行锁读原账单。
func (r *BillingAdminInvoiceExtraRepo) lockOrigin(ctx context.Context, id uint64) (*lockedOrigin, error) {
	var (
		inv     billing.Invoice
		service sql.NullInt64
		product sql.NullInt64
		status  string
		invType string
		cycle   sql.NullString
	)
	err := billingConn(ctx, r.db).QueryRowContext(ctx, lockAdminInvoiceSQL, id).Scan(
		&inv.ID, &inv.InvoiceNo, &inv.UserID, &service, &product,
		&status, &invType, &inv.Currency, &inv.AmountCents, &inv.PaidCents, &cycle,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("adapter: 锁定原账单 %d 失败: %w", id, err)
	}
	inv.Status = billing.InvoiceStatus(status)
	inv.Type = invType
	inv.BillingCycle = billingCycleString(cycle)

	serviceID, err := nullUint64(service)
	if err != nil {
		return nil, fmt.Errorf("adapter: 原账单 %d 的 service_id 非法: %w", id, err)
	}
	productID, err := nullUint64(product)
	if err != nil {
		return nil, fmt.Errorf("adapter: 原账单 %d 的 product_id 非法: %w", id, err)
	}
	return &lockedOrigin{Invoice: inv, ServiceID: serviceID, ProductID: productID}, nil
}

// recheckReversible 在锁内复核原单是否可冲正。
func recheckReversible(origin *lockedOrigin, rev *billing.Invoice) error {
	if origin.Invoice.Status != billing.InvoicePaid {
		return fmt.Errorf("adapter: 原账单 %s 状态为 %s，只有已支付的账单可冲正: %w",
			origin.Invoice.InvoiceNo, origin.Invoice.Status, billing.ErrInvoiceNotReversible)
	}
	if origin.Invoice.Type == billing.InvoiceTypeRedLetter {
		return fmt.Errorf("adapter: 原账单 %s 本身是红字账单，不能再冲正: %w",
			origin.Invoice.InvoiceNo, billing.ErrInvoiceNotReversible)
	}
	if origin.Invoice.PaidCents <= 0 {
		return fmt.Errorf("adapter: 原账单 %s 入账金额为 %d，无可冲正金额: %w",
			origin.Invoice.InvoiceNo, origin.Invoice.PaidCents, billing.ErrInvoiceNotReversible)
	}
	// 冲正金额是负数；其绝对值不得超过原单入账金额。
	if -rev.AmountCents > origin.Invoice.PaidCents {
		return fmt.Errorf("adapter: 冲正金额 %d 超过原单入账金额 %d: %w",
			-rev.AmountCents, origin.Invoice.PaidCents, billing.ErrInvoiceNotReversible)
	}
	return nil
}

// insertRedLetter 写入负数红字账单并回填 ID。
//
// 列与 `insertBillingInvoiceSQL` 的差异：多 `service_id` / `product_id` /
// `config_snapshot` / `remark`。红字单继承原单的 service_id（实例账单页签
// 按 service_id 过滤，不继承就看不到这张冲抵单），**不继承 order_id**
// （红字单是独立冲抵凭证，挂回原订单会让对账把它当成该订单的第二张账单）。
func insertRedLetter(ctx context.Context, conn billingQuerier, origin *lockedOrigin, rev *billing.Invoice, meta *billing.ManualReversalMeta) (uint64, error) {
	snapshot, err := json.Marshal(map[string]any{
		"reversal_type":     "manual_reversal",
		"reversal_of":       origin.Invoice.InvoiceNo,
		"origin_invoice_no": origin.Invoice.InvoiceNo,
		"reason":            meta.Reason,
		"operator_id":       meta.OperatorID,
		"reviewer_id":       meta.ReviewerID,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 序列化冲正快照失败: %w", err)
	}

	res, err := conn.ExecContext(ctx, insertRedLetterSQL,
		rev.InvoiceNo,
		origin.Invoice.UserID,
		origin.Invoice.ID,
		nullU64Arg(origin.ServiceID),
		nullU64Arg(origin.ProductID),
		rev.Type,
		string(rev.Status),
		rev.Currency,
		nullStringArg(billingOptionalString(origin.Invoice.BillingCycle)),
		rev.AmountCents,
		rev.DiscountCents,
		rev.MemberDiscountCents,
		rev.PayableCents,
		rev.PaidCents,
		snapshot,
		nullTimeArg(rev.PaidAt),
		meta.Reason,
		boolToUint8(rev.RequiresRefund),
		string(billing.RefundStateNone),
		rev.CreatedAt,
		rev.UpdatedAt,
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, fmt.Errorf("adapter: 红字账单号 %s 已存在（唯一键冲突）: %w", rev.InvoiceNo, err)
		}
		return 0, fmt.Errorf("adapter: 写入红字账单失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取红字账单自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入红字账单后得到非法自增 ID %d", id)
	}
	return uint64(id), nil
}

// insertRedLetterSQL 写入红字账单。
//
// `requires_refund_state='none'` 配合 `requires_refund` 传 0：
// `ck_refund_state` 要求二者同向（none ⇔ flag=0）。红字单是纠错凭证，
// 不是待退款账单，不应进入待处理队列。
const insertRedLetterSQL = `
INSERT INTO billing_invoices (
  invoice_no, user_id, origin_invoice_id, service_id, product_id,
  type, status, currency, billing_cycle,
  amount_cents, discount_cents, member_discount_cents, payable_cents, paid_cents,
  config_snapshot, paid_at, remark,
  requires_refund, requires_refund_state, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// ─────────────────────────────────────────────────────────────
// 退款标记清除
// ─────────────────────────────────────────────────────────────

// ClearRefundRequirement 在**同一事务**内行锁重读 + CAS 推进到 cleared。
//
// # 为什么要行锁（与冲正同一口径）
//
// 清除标记是资金相关状态变更（它宣告「这笔待退款已处理完」），必须与
// 退款结算（`billing_refund_settlement.go` 把状态推到 `resolved`）、
// 打标（`flagged`）等写入点强串行化。只靠 CAS 也能挡住"状态变了"，
// 但读快照（服务层 `InvoiceLookup.Get`）到提交之间没有任何互斥，
// 两个运营可以对同一账单做出互相矛盾的判断（例如一方按 `flagged` 核销、
// 另一方按 `resolved` 声称已退款），最后谁赢取决于提交顺序。
// `SELECT … FOR UPDATE` 让「重读 → 复核 → 写」在数据库层串行，
// 与 `InsertManualReversal` 的保护方式一致。
//
// # 锁内 0 行 / 状态不匹配
//
// 锁读不到行 → `billing.ErrInvoiceNotFound`（handler 映射 404）。
// 锁内状态已不在 `from` 白名单 → 返回受影响行数 0，由服务层转 409
// （"读到之后被别的运营改了"与"状态本就不允许"对外是同一个并发冲突语义）。
//
// **不清 `requires_refund` 布尔**：它是"曾被打标"的审计痕迹，只增不减；
// 且 `ck_refund_state` 要求 state<>'none' 时 flag=1，写 0 会直接破坏约束。
// 续费阻断看的是 state，`cleared` 已不再阻断（`BlocksRenewal` 只认 flagged）。
func (r *BillingAdminInvoiceExtraRepo) ClearRefundRequirement(ctx context.Context, invoiceID uint64, from []billing.RequiresRefundState, note string) (int64, error) {
	if r == nil || r.db == nil || r.tx == nil {
		return 0, errAdminExtraRepoNotReady
	}
	if invoiceID == 0 {
		return 0, errors.New("adapter: 账单 ID 不能为 0")
	}
	if len(from) == 0 {
		return 0, errors.New("adapter: 清除标记必须指定允许的前置状态")
	}

	placeholders := make([]string, len(from))
	args := make([]any, 0, len(from)+1)
	args = append(args, note, invoiceID)
	for i, st := range from {
		placeholders[i] = "?"
		args = append(args, string(st))
	}
	query := clearRefundRequirementSQLPrefix + " (" + strings.Join(placeholders, ",") + ")"

	var affected int64
	err := r.tx.RunInTx(ctx, func(txCtx context.Context) error {
		// ── 1. 行锁重读当前状态 ──
		var state string
		serr := billingConn(txCtx, r.db).
			QueryRowContext(txCtx, lockInvoiceRefundStateSQL, invoiceID).Scan(&state)
		if serr != nil {
			if errors.Is(serr, sql.ErrNoRows) {
				return billing.ErrInvoiceNotFound
			}
			return fmt.Errorf("adapter: 行锁读取账单 %d 的退款标记失败: %w", invoiceID, serr)
		}
		// ── 2. 锁内复核前置状态：不在白名单时直接 0 行，不发无谓的 UPDATE ──
		allowed := false
		for _, st := range from {
			if billing.RequiresRefundState(state) == st {
				allowed = true
				break
			}
		}
		if !allowed {
			affected = 0
			return nil
		}
		// ── 3. CAS 写入（WHERE 仍带白名单：与锁内复核互为兜底） ──
		res, eerr := billingConn(txCtx, r.db).ExecContext(txCtx, query, args...)
		if eerr != nil {
			return fmt.Errorf("adapter: 清除账单 %d 的退款标记失败: %w", invoiceID, eerr)
		}
		n, rerr := res.RowsAffected()
		if rerr != nil {
			return fmt.Errorf("adapter: 读取受影响行数失败: %w", rerr)
		}
		affected = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// lockInvoiceRefundStateSQL 行锁读取待清除的退款标记状态。
//
// 只取一列：本操作用不到账单的其余字段，多读一列就多一份「列集随 schema
// 演进漂移」的维护面（`lockAdminInvoiceSQL` 服务于冲正，列集不同）。
const lockInvoiceRefundStateSQL = `
SELECT requires_refund_state
FROM billing_invoices
WHERE id = ?
FOR UPDATE`

// clearRefundRequirementSQLPrefix 是 CAS 更新的固定前缀。
//
// **`IN (...)` 里的前置状态由调用方按"处理方式"给出**，不是任意状态：
// 否则运营可以对着"还没退款"的账单声称"已退款"，把状态直接推到终态。
const clearRefundRequirementSQLPrefix = `
UPDATE billing_invoices
SET requires_refund_state    = 'cleared',
    requires_refund_note     = COALESCE(NULLIF(?, ''), requires_refund_note),
    requires_refund_cleared_at = UTC_TIMESTAMP(3),
    updated_at               = UTC_TIMESTAMP(3)
WHERE id = ? AND requires_refund_state IN`

// ─────────────────────────────────────────────────────────────
// 会员摘要
// ─────────────────────────────────────────────────────────────

// IdentityUserBriefRepo 实现 `billing.UserBriefReader`（只读投影）。
//
// 读 `identity_users` 的脱敏列。**只查 phone_masked，不查 phone**：
// 完整手机号没有任何管理端列表展示需求，多回一列就多一份泄露面。
type IdentityUserBriefRepo struct {
	db *sql.DB
}

// NewIdentityUserBriefRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewIdentityUserBriefRepo(db *sql.DB) (*IdentityUserBriefRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &IdentityUserBriefRepo{db: db}, nil
}

var _ billing.UserBriefReader = (*IdentityUserBriefRepo)(nil)

// GetBriefs 批量返回会员摘要。
func (r *IdentityUserBriefRepo) GetBriefs(ctx context.Context, ids []uint64) (map[uint64]billing.UserBrief, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: 会员摘要仓储未初始化")
	}
	out := make(map[uint64]billing.UserBrief, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	query := "SELECT id, account, display_name, phone_masked, customer_type" +
		" FROM identity_users WHERE id IN (" + strings.Join(placeholders, ",") + ")"

	rows, err := billingConn(ctx, r.db).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询会员摘要失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id       uint64
			account  sql.NullString
			display  sql.NullString
			phone    sql.NullString
			customer sql.NullString
		)
		if serr := rows.Scan(&id, &account, &display, &phone, &customer); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描会员摘要行失败: %w", serr)
		}
		out[id] = billing.UserBrief{
			ID:           id,
			Account:      billingStringOrEmpty(account),
			DisplayName:  billingStringOrEmpty(display),
			PhoneMasked:  billingStringOrEmpty(phone),
			CustomerType: billingStringOrEmpty(customer),
		}
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历会员摘要结果集失败: %w", rerr)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// appendLikeEscape 在含 LIKE 的查询末尾补 `ESCAPE '!'`。
//
// MySQL 的 `ESCAPE` 不是全局设置，必须逐条 LIKE 声明。`escapeLike` 用 `!`
// 作转义符，因此每条 LIKE 都要跟 `ESCAPE '!'`。
// 这里用字符串替换而不是在片段里硬编码，是为了让 where 片段保持可读；
// 只有真正含 LIKE 的查询才会触发替换（其余原样返回）。
func appendLikeEscape(query, where string) string {
	if !strings.Contains(where, "LIKE ?") {
		return query
	}
	return strings.ReplaceAll(query, "LIKE ?", "LIKE ? ESCAPE '!'")
}
