package billing

// 客户端取消账单 / 取消订单（`clientCancelInvoice` / `clientCancelOrder`）。
//
// # 契约
//
//   - `POST /api/v1/client/billing/invoices/{id}/cancel` → 204
//     spec：仅 `unpaid` / `partially_paid` 可取消；已支付账单走退款流程。
//   - `POST /api/v1/client/billing/orders/{id}/cancel` → 204
//     spec：仅未支付订单可取消；关联账单同时取消。
//
// # 归属口径（本批统一 404）
//
// 硬规则是「身份只从 claims 取，越权 404」。因此「不存在」与「属于别人」
// 在本文件里返回**同一个** `ErrInvoiceNotFound` / `ErrOrderNotFound`，
// 由 handler 统一映射成 404，不泄露存在性。
// （`http.go` 的 GET 详情按 API-DESIGN §1.7 返回 403，是既有口径；
// 两者不一致已登记，需产品/规范侧收敛，本文件不擅自改既有端点。）
//
// # 为什么取消要用「事务内行锁」而不是 `LockManager`
//
// 取消与支付必须互斥：取消把账单推进到 cancelled 后，任何支付都不应再成功。
// `LockManager` 是进程内/Redis 锁，跨实例语义依赖实现；`SELECT … FOR UPDATE`
// 是数据库层面的强串行化，且与支付路径的 `MarkPaid` CAS 天然互斥
// （支付会等锁，取消提交后 CAS 影响 0 行 → 支付失败回滚）。
// 因此这里用行锁 + CAS 双重保护，不引入第二把应用锁。
//
// # 已收款账单不允许取消
//
// spec 写了 `partially_paid` 可取消，但本项目**没有任何部分支付的写入点**
// （`MarkPaid` 只做全额落账），且取消一张已收款的账单会留下「钱收了、账没了」
// 的悬空收款。因此 `paid_cents > 0` 一律 409 并指路退款流程。
// 这与契约的偏差已写入 `coordinatorTodo`，由协调者裁定是否补「取消即退款」。
//
// # 已知限制：有 pending 网关单时拒绝取消（fail-closed）
//
// 混付成功时余额已预扣、网关单为 pending。关闭网关单会让那笔预扣**永久滞留**
// ——本仓没有「按 pending 单回补余额」的能力（旧系统 `restoreReservedMixBalance`
// 尚无 Go 等价实现，见 `mixpay_http.go` 装配清单）。因此本服务遇到 pending
// 网关单直接 409，把「等超时/手动撤销」作为唯一出口，而不是关单后把钱丢给人工。
// 缺口已登记在 `coordinatorTodo`：补 `finance_deduct_refs` + 按单回补后，
// 这里应改为「关单 + 回补 + 取消」。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 账单取消
// ─────────────────────────────────────────────────────────────

// InvoiceCancelWriter 是账单取消的写入契约。
//
// 两个方法都**必须在事务内调用**（由服务层经 TxRunner 保证）：
// 取消账单与级联取消订单必须同生共死，否则会留下
// 「账单已取消、订单仍待支付」的中间态。
type InvoiceCancelWriter interface {
	// CancelUnpaidInvoice 以 CAS 把账单从 unpaid 推进到 cancelled。
	//
	// 条件必须包含 `paid_cents = 0`：这是「已收款不取消」的最后一道防线，
	// 即使服务层的校验被绕过，也不会把一张收过钱的账单改成已取消。
	// 返回受影响行数（0 = 状态已被并发推进或已有收款）。
	CancelUnpaidInvoice(ctx context.Context, invoiceID uint64, at time.Time) (int64, error)

	// CancelPendingOrderOfInvoice 取消账单所属的 pending 订单。
	//
	// 一个订单可能有多张账单（首付 + 补差）：只要该订单还有已付/已退账单，
	// 就不能因「取消其中一张未付账单」而把整个订单取消掉。
	// 因此实现必须以「该订单不存在其他 paid/refunded 账单」为前提。
	// 返回受影响行数（0 = 无挂单或订单已非 pending）。
	CancelPendingOrderOfInvoice(ctx context.Context, invoiceID uint64, at time.Time) (int64, error)
}

// PendingPaymentLister 统计待支付的网关单。
//
// **为什么取消前必须查它**：混付成功时余额已预扣、网关单 pending。
// 此时关闭网关单会让那笔预扣**永久滞留**（本仓没有「按 pending 单回补余额」
// 的能力，旧系统 `restoreReservedMixBalance` 尚无 Go 等价实现）。
// 因此本服务遇到 pending 网关单时**拒绝取消**（fail-closed），
// 而不是关单后再丢给人工排查——见本文件头「已知限制」。
type PendingPaymentLister interface {
	// CountPendingForInvoice 返回账单下 `status='pending'` 的支付单数量。
	CountPendingForInvoice(ctx context.Context, invoiceID uint64) (int64, error)
	// CountPendingForOrder 返回订单（含其全部账单）下 pending 支付单数量。
	CountPendingForOrder(ctx context.Context, orderID uint64) (int64, error)
}

// InvoiceCancelService 是客户端取消账单的用例。
type InvoiceCancelService struct {
	fresh   InvoiceFreshReader
	writer  InvoiceCancelWriter
	pending PendingPaymentLister
	tx      TxRunner
	auditor Auditor
	now     func() time.Time
}

// NewInvoiceCancelService 构造服务。
//
// 所有依赖 fail-closed：缺任何一环都会让取消变成「改了一半」的半成品，
// 资金域不接受降级运行。
func NewInvoiceCancelService(
	fresh InvoiceFreshReader,
	writer InvoiceCancelWriter,
	pending PendingPaymentLister,
	tx TxRunner,
	auditor Auditor,
) (*InvoiceCancelService, error) {
	if fresh == nil {
		return nil, errors.New("billing: InvoiceFreshReader 不能为 nil（取消必须在行锁内重读）")
	}
	if writer == nil {
		return nil, errors.New("billing: InvoiceCancelWriter 不能为 nil")
	}
	if pending == nil {
		return nil, errors.New("billing: PendingPaymentLister 不能为 nil（否则会关掉带余额预扣的支付单）")
	}
	if tx == nil {
		return nil, errors.New("billing: TxRunner 不能为 nil（取消与副作用必须同事务）")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil（资金相关状态变更必须留痕）")
	}
	return &InvoiceCancelService{fresh: fresh, writer: writer, pending: pending, tx: tx, auditor: auditor, now: time.Now}, nil
}

// Cancel 取消一张未支付的账单。
//
// 幂等：账单已是 cancelled 时不再报错，返回当前快照——客户端重试不会得到 409。
func (s *InvoiceCancelService) Cancel(ctx context.Context, invoiceID, userID uint64) (*Invoice, error) {
	if invoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	if err := validateUserID(userID); err != nil {
		return nil, err
	}

	var (
		out *Invoice
		// changed 记录本次调用是否真的推进了状态。
		//
		// 幂等重试（账单已是 cancelled）不改任何东西，也不写审计：
		// 重复写一条「取消账单」的审计会让事后按审计条数统计取消量时翻倍。
		changed bool
	)
	err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		inv, err := s.fresh.GetForUpdate(txCtx, invoiceID)
		if err != nil {
			return err
		}
		// 接口允许 (nil, nil)；直接解引用会 panic 成 500，且把「实现缺陷」
		// 伪装成「服务故障」。这里按不存在处理（404），与 payment_query.go
		// 的 `inv == nil` 分支同一口径。
		if inv == nil {
			return ErrInvoiceNotFound
		}
		// 归属校验：越权与不存在返回同一个哨兵（handler 统一 404）。
		if inv.UserID != userID {
			return ErrInvoiceNotFound
		}

		switch inv.Status {
		case InvoiceCancelled:
			// 幂等：已是目标状态，直接返回快照。
			out = inv
			return nil
		case InvoicePaid:
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 已支付，不允许取消；请走退款流程", inv.InvoiceNo)
		case InvoiceRefunded:
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 已退款，不允许取消", inv.InvoiceNo)
		case InvoiceUnpaid:
			// 唯一允许主动取消的状态。
		default:
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 状态为 %q，不允许取消", inv.InvoiceNo, inv.Status)
		}

		// 已收款的「unpaid」只可能来自历史数据或部分支付：取消会留下悬空收款。
		if inv.PaidCents > 0 {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 已收款 %d 分，取消会留下无法追溯的收款；请先退款", inv.InvoiceNo, inv.PaidCents)
		}

		// 存在 pending 网关单时拒绝：关闭它会丢掉该单预扣的余额（本仓暂无按单回补能力）。
		n, perr := s.pending.CountPendingForInvoice(txCtx, invoiceID)
		if perr != nil {
			return perr
		}
		if n > 0 {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 有 %d 笔待支付的网关支付单，取消会使预付余额失去凭证；请等待支付单超时或被撤销后再试",
				inv.InvoiceNo, n)
		}

		at := s.now()
		updated, uerr := s.writer.CancelUnpaidInvoice(txCtx, invoiceID, at)
		if uerr != nil {
			return uerr
		}
		if updated == 0 {
			return errs.Newf(errs.CodeFINConcurrentModified,
				"账单 %d 状态已被并发推进，取消未生效，请刷新后重试", invoiceID)
		}
		// 级联取消挂单。订单下有其他已付账单时实现方不会取消订单（0 行），
		// 这不影响账单取消本身的正确性，因此不把 0 行当失败。
		if _, oerr := s.writer.CancelPendingOrderOfInvoice(txCtx, invoiceID, at); oerr != nil {
			return oerr
		}
		inv.Status = InvoiceCancelled
		inv.CancelledAt = &at
		inv.UpdatedAt = at
		out = inv
		changed = true
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 审计在事务提交之后：状态已落库，审计失败只能告警补记，不能回滚已生效的取消。
	// 幂等重试不写审计（没有发生新的状态变更）。
	if changed {
		if aerr := s.auditor.Record(ctx, "billing.invoice.cancel", "invoice", invoiceID,
			fmt.Sprintf("客户端取消账单 %s（用户 %d）", out.InvoiceNo, userID)); aerr != nil {
			return nil, fmt.Errorf("billing: 账单 %d 已取消但审计写入失败，需补记: %w", invoiceID, aerr)
		}
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 订单取消
// ─────────────────────────────────────────────────────────────

// OrderForUpdater 是订单的行锁读取能力（取消必须在锁内判定状态）。
type OrderForUpdater interface {
	// GetForUpdate 在事务内行锁读订单；不存在返回 `ErrOrderNotFound`。
	GetForUpdate(ctx context.Context, orderID uint64) (*Order, error)
}

// OrderCancelWriter 是订单取消的写入契约（同样必须在事务内调用）。
type OrderCancelWriter interface {
	// CancelPendingOrder 以 CAS 把订单从 pending 推进到 cancelled。
	//
	// 实现必须同时要求「该订单下不存在 paid/refunded 账单」：
	// 订单已收款却改成 cancelled 会留下悬空收款。
	CancelPendingOrder(ctx context.Context, orderID uint64, at time.Time) (int64, error)
	// CancelUnpaidInvoicesOfOrder 级联取消该订单下的全部未付账单。
	//
	// **不得取消已付/已退账单**：订单取消只处理「还没付钱」的凭证。
	CancelUnpaidInvoicesOfOrder(ctx context.Context, orderID uint64, at time.Time) (int64, error)
}

// OrderCancelService 是客户端取消订单的用例。
type OrderCancelService struct {
	orders  OrderForUpdater
	writer  OrderCancelWriter
	pending PendingPaymentLister
	tx      TxRunner
	auditor Auditor
	now     func() time.Time
}

// NewOrderCancelService 构造服务。
func NewOrderCancelService(
	orders OrderForUpdater,
	writer OrderCancelWriter,
	pending PendingPaymentLister,
	tx TxRunner,
	auditor Auditor,
) (*OrderCancelService, error) {
	if orders == nil {
		return nil, errors.New("billing: OrderForUpdater 不能为 nil（取消必须在行锁内重读）")
	}
	if writer == nil {
		return nil, errors.New("billing: OrderCancelWriter 不能为 nil")
	}
	if pending == nil {
		return nil, errors.New("billing: PendingPaymentLister 不能为 nil（否则会关掉带余额预扣的支付单）")
	}
	if tx == nil {
		return nil, errors.New("billing: TxRunner 不能为 nil（订单与账单必须同事务取消）")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil（资金相关状态变更必须留痕）")
	}
	return &OrderCancelService{orders: orders, writer: writer, pending: pending, tx: tx, auditor: auditor, now: time.Now}, nil
}

// Cancel 取消一张未支付的订单，并级联取消其未付账单。
//
// 幂等：订单已 cancelled 时重复调用直接返回快照。
func (s *OrderCancelService) Cancel(ctx context.Context, orderID, userID uint64) (*Order, error) {
	if orderID == 0 {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid, "订单 ID 不能为 0")
	}
	if err := validateUserID(userID); err != nil {
		return nil, err
	}

	var (
		out *Order
		// changed 记录本次是否真的推进了状态（幂等重试不写审计，见账单侧同名注释）。
		changed bool
	)
	err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		o, err := s.orders.GetForUpdate(txCtx, orderID)
		if err != nil {
			return err
		}
		// 同账单侧：接口允许 (nil, nil)，解引用会 panic 成 500。
		if o == nil {
			return ErrOrderNotFound
		}
		if o.UserID != userID {
			return ErrOrderNotFound
		}

		switch o.Status {
		case OrderCancelled:
			out = o
			return nil
		case OrderPaid:
			return errs.Newf(errs.CodeBILOrderStatusInvalid,
				"订单 %s 已支付，不允许取消；请走退款流程", o.OrderNo)
		case OrderRefunded:
			return errs.Newf(errs.CodeBILOrderStatusInvalid,
				"订单 %s 已退款，不允许取消", o.OrderNo)
		case OrderPending:
			// 唯一允许主动取消的状态。
		default:
			return errs.Newf(errs.CodeBILOrderStatusInvalid,
				"订单 %s 状态为 %q，不允许取消", o.OrderNo, o.Status)
		}

		// pending 网关单会带着余额预扣，关闭它就丢凭证（同账单取消的口径）。
		n, perr := s.pending.CountPendingForOrder(txCtx, orderID)
		if perr != nil {
			return perr
		}
		if n > 0 {
			return errs.Newf(errs.CodeBILOrderStatusInvalid,
				"订单 %s 有 %d 笔待支付的网关支付单，取消会使预付余额失去凭证；请等待支付单超时或被撤销后再试",
				o.OrderNo, n)
		}

		at := s.now()
		updated, cerr := s.writer.CancelPendingOrder(txCtx, orderID, at)
		if cerr != nil {
			return cerr
		}
		if updated == 0 {
			return errs.Newf(errs.CodeFINConcurrentModified,
				"订单 %d 状态已被并发推进，取消未生效，请刷新后重试", orderID)
		}
		// 级联取消未付账单：订单取消后这些凭证已无支付入口，留着只会阻塞统计。
		if _, ierr := s.writer.CancelUnpaidInvoicesOfOrder(txCtx, orderID, at); ierr != nil {
			return ierr
		}
		o.Status = OrderCancelled
		o.CancelledAt = &at
		out = o
		changed = true
		return nil
	})
	if err != nil {
		return nil, err
	}

	if changed {
		if aerr := s.auditor.Record(ctx, "billing.order.cancel", "order", orderID,
			fmt.Sprintf("客户端取消订单 %s（用户 %d）", out.OrderNo, userID)); aerr != nil {
			return nil, fmt.Errorf("billing: 订单 %d 已取消但审计写入失败，需补记: %w", orderID, aerr)
		}
	}
	return out, nil
}
