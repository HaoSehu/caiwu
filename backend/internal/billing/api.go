package billing

// 本文件是 **billing 域的唯一导出面**（域隔离硬规则第 6 条）。
//
// 其它域只能 import `internal/billing`（本包根），不得 import 其子目录。
// 对外符号一律在此显式列出，便于审计「这个域暴露了什么」。
//
// 当前导出：
//   - 类型：Order / Invoice / Page / PageMeta
//   - 枚举：OrderStatus / InvoiceStatus / RequiresRefundState
//   - 服务：OrderService / InvoiceService
//   - 构造：NewOrderService / NewInvoiceService
//   - 错误：ErrOrderNotFound / ErrInvoiceNotFound
//
// 后续批次会追加：PaymentService（支付）、CallbackService（回调）、
// RefundService（退款）、EntitlementRevoker（权益回收接口）。

import "context"

// InvoiceReader 是**只读**账单能力，供其它域通过依赖倒置使用。
//
// 消费方（如 finance 的对账）在自己的包里定义等价接口，由 `cmd/` 注入。
// 本域不得反向 import 消费方。
type InvoiceReader interface {
	Get(ctx context.Context, id uint64) (*Invoice, error)
	ListByOrder(ctx context.Context, orderID uint64) ([]Invoice, error)
}

// 编译期断言：InvoiceService 满足 InvoiceReader。
var _ InvoiceReader = (*InvoiceService)(nil)

// Auditor 记录资金相关操作的审计。
//
// 由 `cmd/` 注入（通常是 `platform/audit` 的适配器）。
// **不得为 nil**：支付、退款等操作必须有审计痕迹。
type Auditor interface {
	Record(ctx context.Context, action string, targetType string, targetID uint64, detail string) error
}

// LockManager 提供**账单级锁**（C-BIL-008）。
//
// 「同一张账单的支付受账单级锁保护，不允许交叉并发支付」——
// 这是支付路径的核心并发控制，不是可选优化。
type LockManager interface {
	// WithInvoiceLock 在持有账单锁的情况下执行 fn。
	//
	// 实现要求：同一 invoiceID 的并发调用必须串行化；
	// 锁必须有超时（防止死锁饿死整个支付链路）。
	WithInvoiceLock(ctx context.Context, invoiceID uint64, fn func(ctx context.Context) error) error
}
