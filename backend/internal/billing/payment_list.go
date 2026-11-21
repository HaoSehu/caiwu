package billing

// 客户端支付记录列表与详情（`clientListPayments` / `clientGetPayment`）。
//
// # 契约
//
//	GET /api/v1/client/payments          → 200 分页（`Payment`）
//	GET /api/v1/client/payments/{id}     → 200 `Payment` / 404
//
// spec 两条端点都只声明 200/404（详情没有 403），因此「不存在」与
// 「属于别人」返回**同一个** `ErrPaymentNotFound`，由 handler 统一映射成 404，
// 不泄露存在性——与 `cancel.go` / `payment_query.go` / `recharge_http.go`
// 同一口径（`http.go` GET 详情的 403 是既有口径，差异已登记）。
//
// # 为什么在 SQL 里按 user_id 过滤，而不是读出来再判归属
//
// 两点：
//   - 越权探测不该把别人的行读进进程内存（日志、panic 栈、探针都可能泄露）；
//   - `WHERE id = ? AND user_id = ?` 让「不存在」与「不是你的」在数据库层
//     就归并成同一结果，服务层无需分叉，也就不可能忘记分叉。
//
// # 与 `PaymentRepository` 的关系
//
// 不复用 `PaymentRepository.GetByID`：它的契约是「不存在返回 (nil, nil)」，
// 服务于 `PaymentService.QueryStatus`（那个用例自己判 nil）。本用例需要
// 「不存在」与「存储故障」可区分（前者 404、后者 500），用哨兵更直接，
// 与 `payment_query.go` 的 `InvoicePaymentReader` 同构。

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// ClientPaymentReader 是客户端支付列表/详情需要的只读能力面。
//
// 三个方法都以 `user_id` 为条件：归属判断在 SQL 层完成，服务层不做
// 「先读后判」——那样会在两次操作之间留下一个「读到别人的行」的窗口，
// 且漏判时没有任何编译期信号。
type ClientPaymentReader interface {
	// ListByUser 按用户分页列支付记录（主键倒序：最新的在前）。
	ListByUser(ctx context.Context, userID uint64, limit, offset int32) ([]Payment, error)
	// CountByUser 统计该用户的支付记录总数。
	CountByUser(ctx context.Context, userID uint64) (int64, error)
	// GetOwnedPayment 读一笔**属于该用户**的支付记录。
	//
	// 不存在或不属于该用户时返回 `ErrPaymentNotFound`（两者同形，不泄露存在性）。
	GetOwnedPayment(ctx context.Context, paymentID, userID uint64) (*Payment, error)
}

// ClientPaymentQueryService 是客户端支付记录查询用例。
type ClientPaymentQueryService struct {
	repo ClientPaymentReader
}

// NewClientPaymentQueryService 构造服务；仓储为 nil 即拒绝（fail-closed）。
func NewClientPaymentQueryService(repo ClientPaymentReader) (*ClientPaymentQueryService, error) {
	if repo == nil {
		return nil, errors.New("billing: ClientPaymentReader 不能为 nil")
	}
	return &ClientPaymentQueryService{repo: repo}, nil
}

// ListByUser 按用户分页列支付记录。
//
// 复用 `paginate`（order.go）：分页归一、total==0 短路、空切片归一
// 三处语义与订单/账单列表完全一致，不另写一份。
func (s *ClientPaymentQueryService) ListByUser(
	ctx context.Context,
	userID uint64,
	page, size int32,
) (*Page[Payment], error) {
	return paginate(ctx, userID, page, size,
		func(c context.Context) (int64, error) {
			n, cerr := s.repo.CountByUser(c, userID)
			if cerr != nil {
				return 0, fmt.Errorf("billing: 统计支付记录数失败: %w", cerr)
			}
			return n, nil
		},
		func(c context.Context, limit, offset int32) ([]Payment, error) {
			list, lerr := s.repo.ListByUser(c, userID, limit, offset)
			if lerr != nil {
				return nil, fmt.Errorf("billing: 查询支付记录失败: %w", lerr)
			}
			return list, nil
		},
	)
}

// Get 查询一笔属于调用方的支付记录。
//
// 归属由仓储的 SQL 条件保证；这里只把「不存在 / 不属于你」统一成
// `ErrPaymentNotFound`，绝不把两种情形分叉成不同的错误码。
func (s *ClientPaymentQueryService) Get(ctx context.Context, paymentID, userID uint64) (*Payment, error) {
	if paymentID == 0 {
		// 与 `payment_query.go` 同码：路径里的 ID 非法属于参数问题，
		// 但 handler 已在解析阶段拦下（422），走到这里是内部调用方违约。
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "支付 ID 不能为 0")
	}
	if err := validateUserID(userID); err != nil {
		return nil, err
	}

	p, err := s.repo.GetOwnedPayment(ctx, paymentID, userID)
	if err != nil {
		if errors.Is(err, ErrPaymentNotFound) {
			return nil, err
		}
		// 存储故障必须原样上抛：伪装成 404 会让客户端以为「支付记录不存在」
		// 而放弃重试，把一次数据库抖动变成一次静默的数据丢失。
		return nil, fmt.Errorf("billing: 查询支付记录 %d 失败: %w", paymentID, err)
	}
	if p == nil {
		// 适配器允许 (nil, nil)；解引用会 panic 成 500 并掩盖实现缺陷。
		return nil, ErrPaymentNotFound
	}
	return p, nil
}
