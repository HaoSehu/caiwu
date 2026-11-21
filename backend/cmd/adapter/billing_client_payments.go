package adapter

// 客户端支付记录的只读仓储（`clientListPayments` / `clientGetPayment`）。
//
// # 对应关系
//
//	BillingClientPaymentRepo → billing.ClientPaymentReader
//
// # 为什么单独一个类型，而不是给 `BillingPaymentRepo` 加方法
//
// `BillingPaymentRepo` 实现的是 `billing.PaymentRepository`，它的 `GetByID`
// 契约是「不存在返回 (nil, nil)」且**不带归属条件**——它服务于
// `PaymentService.QueryStatus`（内部调用，自己判归属）。客户端查询需要的是
// 「按 user_id 过滤、不存在与他人同形」的语义，混进同一个类型会让
// 「哪些方法带归属检查」变成一个只能靠读注释回答的问题。
//
// # 归属写在 SQL 的 WHERE 里
//
// `WHERE id = ? AND user_id = ?`：不存在与不属于该用户返回同一个
// `billing.ErrPaymentNotFound`。不在 Go 里做「先读后判」，因为那会把别人的行
// 读进进程内存（日志/探针/panic 栈都可能泄露），且漏判时没有任何编译期信号。
//
// # 复用列集与行映射
//
// 复用 `billingPaymentColumns` / `billingPaymentRow` / `toBillingPayment`
// （定义在 billing.go）：同一份列集与同一份状态映射，避免「列表读到的支付单
// 与详情不一致」（例如列表漏了 payment_no，客户端无法对账）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/billing"
)

// BillingClientPaymentRepo 实现 `billing.ClientPaymentReader`。
type BillingClientPaymentRepo struct {
	db *sql.DB
}

// NewBillingClientPaymentRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingClientPaymentRepo(db *sql.DB) (*BillingClientPaymentRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingClientPaymentRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期就暴露。
var _ billing.ClientPaymentReader = (*BillingClientPaymentRepo)(nil)

// ListByUser 按用户分页列支付记录（主键倒序：最新在前）。
//
// 不在这里做 limit/offset 的归一：服务层（`paginate`）已把二者夹在
// [1, MaxPageSize] 与合法 offset 内；适配器再夹一次会让「服务层漏夹」
// 这类缺陷永不暴露。
func (r *BillingClientPaymentRepo) ListByUser(
	ctx context.Context,
	userID uint64,
	limit, offset int32,
) ([]billing.Payment, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx,
		listClientPaymentsByUserSQL, userID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询用户 %d 的支付记录失败: %w", userID, err)
	}
	defer rows.Close()

	out := make([]billing.Payment, 0, limit)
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

// CountByUser 统计该用户的支付记录总数。
func (r *BillingClientPaymentRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	var n int64
	if err := billingConn(ctx, r.db).
		QueryRowContext(ctx, countClientPaymentsByUserSQL, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计用户 %d 的支付记录失败: %w", userID, err)
	}
	return n, nil
}

// GetOwnedPayment 读一笔属于该用户的支付记录。
//
// 不存在或不属于该用户 → `billing.ErrPaymentNotFound`（同形，不泄露存在性）。
// 存储故障原样上抛（服务层据此返回 500，而不是伪装成 404）。
func (r *BillingClientPaymentRepo) GetOwnedPayment(
	ctx context.Context,
	paymentID, userID uint64,
) (*billing.Payment, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	var row billingPaymentRow
	err := row.scan(billingConn(ctx, r.db).
		QueryRowContext(ctx, getClientPaymentOwnedSQL, paymentID, userID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrPaymentNotFound
		}
		return nil, fmt.Errorf("adapter: 读取用户 %d 的支付记录 %d 失败: %w", userID, paymentID, err)
	}
	p, cerr := toBillingPayment(&row)
	if cerr != nil {
		return nil, cerr
	}
	if p == nil {
		// 行扫描成功却得到 nil 属于实现违约；按「不存在」处理不让上层解引用 panic。
		return nil, billing.ErrPaymentNotFound
	}
	return p, nil
}

// listClientPaymentsByUserSQL 按主键倒序：`id` 与 `created_at` 同向，
// 与账单/订单列表的排序口径一致；`idx_user_status_created` 覆盖 user_id 前缀。
const listClientPaymentsByUserSQL = `
SELECT ` + billingPaymentColumns + `
FROM billing_payments
WHERE user_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?`

const countClientPaymentsByUserSQL = `
SELECT COUNT(*) FROM billing_payments WHERE user_id = ?`

// getClientPaymentOwnedSQL 的 `user_id = ?` 是归属的唯一实现点：
// 不存在与不属于该用户都命中 0 行，服务层无从分叉（也就不可能分叉错）。
const getClientPaymentOwnedSQL = `
SELECT ` + billingPaymentColumns + `
FROM billing_payments
WHERE id = ? AND user_id = ?`
