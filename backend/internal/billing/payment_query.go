package billing

// 客户端查询单笔支付（`clientGetInvoicePayment`）。
//
// # 契约
//
// `GET /api/v1/client/billing/invoices/{id}/payments/{payment_id}` → 200 `Payment`
// spec：主动查询网关状态，不依赖异步回调（对应能力 C-BIL-015）。
//
// # 本实现做什么 / 不做什么
//
// 做：
//   - 归属校验（支付单必须属于路径里的账单，账单必须属于 claims 用户）；
//   - 返回**本地**支付记录（含 spec 必填的 `payment_no`）；
//   - 与 `PaymentService.QueryStatus` 互相独立：那条路径需要
//     `PaymentGatewayQuerier`，而本仓**尚无任何网关查询实现**
//     （`adapter.MixGatewayBridge` 的 `Precreator` 也还是 nil）。
//
// 不做（不伪造）：
//   - 不返回网关侧的实时状态。没有 Querier 就编不出 `gateway_payload` / `paid_at`，
//     编出来会让客户端以为「再查一次就会变 succeeded」。契约偏差已登记在
//     文件末尾与 `coordinatorTodo`。
//
// # 归属口径
//
// 「支付单不存在」「支付单属于别的账单」「账单属于别人」三种情形
// **统一返回同一个哨兵**，由 handler 映射成 404，不泄露存在性
// （与 `cancel.go` 同一口径；与 `http.go` GET 详情的 403 口径的差异已登记）。

import (
	"context"
	"errors"

	"caiwu/reconstruction/internal/platform/errs"
)

// ErrPaymentNotFound 表示支付记录不存在（或不属于调用方可见的账单）。
var ErrPaymentNotFound = errors.New("billing: 支付记录不存在")

// InvoicePaymentReader 是本用例需要的只读能力面。
//
// 收窄而不是直接依赖 `PaymentRepository` + `InvoiceRepository`：
// HTTP 层只关心「按账单查一笔支付」，这样测试注入替身时不必伪造整套仓储。
type InvoicePaymentReader interface {
	// GetInvoiceForRead 按 ID 读账单（不加锁）。
	GetInvoiceForRead(ctx context.Context, invoiceID uint64) (*Invoice, error)
	// GetPaymentForRead 按 ID 读支付记录；不存在时返回 `ErrPaymentNotFound`。
	GetPaymentForRead(ctx context.Context, paymentID uint64) (*Payment, error)
}

// InvoicePaymentQueryService 是客户端支付查询用例。
type InvoicePaymentQueryService struct {
	repo InvoicePaymentReader
}

// NewInvoicePaymentQueryService 构造服务。
func NewInvoicePaymentQueryService(repo InvoicePaymentReader) (*InvoicePaymentQueryService, error) {
	if repo == nil {
		return nil, errors.New("billing: InvoicePaymentReader 不能为 nil")
	}
	return &InvoicePaymentQueryService{repo: repo}, nil
}

// Get 查询账单下的一笔支付记录。
//
// 归属校验的顺序刻意是「先账单、后支付单」：先确认账单属于调用方，
// 再确认支付单挂在这张账单上。反过来的话，一次「支付单属于别人的账单」
// 的探测会先命中支付单存在性——虽然响应同为 404，但日志与审计里的
// 先后顺序会影响事后排查是否能分辨探测行为。
func (s *InvoicePaymentQueryService) Get(ctx context.Context, invoiceID, paymentID, userID uint64) (*Payment, error) {
	if invoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	if paymentID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "支付 ID 不能为 0")
	}
	if err := validateUserID(userID); err != nil {
		return nil, err
	}

	inv, err := s.repo.GetInvoiceForRead(ctx, invoiceID)
	if err != nil {
		// 账单**不存在**与他人账单统一成「支付记录不存在」（同一 404，不泄露存在性）；
		// 存储故障等其它错误原样上抛（那不是「查不到」，不能伪装成 404）。
		if errors.Is(err, ErrInvoiceNotFound) {
			return nil, ErrPaymentNotFound
		}
		return nil, err
	}
	if inv == nil || inv.UserID != userID {
		return nil, ErrPaymentNotFound
	}

	p, err := s.repo.GetPaymentForRead(ctx, paymentID)
	if err != nil {
		return nil, err
	}
	if p == nil || p.InvoiceID != invoiceID {
		return nil, ErrPaymentNotFound
	}
	return p, nil
}

// paymentNoFallback 在库内单号缺失时构造一个**可辨识**的占位号。
//
// 只在历史脏数据（`payment_no` 为空）时触发：spec 把 `payment_no` 标为必填，
// 返回空串会让客户端把「字段缺失」当成「支付单号为空」。占位号带
// `LEGACY-` 前缀，一看就知道不是真的可检索单号，不会误导对账。
func paymentNoFallback(p *Payment) string {
	if p.PaymentNo != "" {
		return p.PaymentNo
	}
	return "LEGACY-" + formatID(p.ID)
}

// ensureClientInvoiceOwned 是客户端资源归属校验的**唯一实现**。
//
// 口径（硬规则）：身份只从 claims 取；「不存在」与「属于别人」返回**同一个**
// `PLT_NOT_FOUND`，不泄露存在性。`cancel.go` / `pay_http.go` / `payment_query.go`
// 三处都走它——两份实现迟早分叉（一份改 403、一份留 404），形成可枚举信号。
//
// 只读、不加锁：权威判断仍在各用例的锁内（快照可能在此之后变化）。
func (h *Handler) ensureClientInvoiceOwned(ctx context.Context, invoiceID, userID uint64) error {
	inv, err := h.invoices.Get(ctx, invoiceID)
	if err != nil {
		return notFoundIf(err, ErrInvoiceNotFound, "账单不存在")
	}
	if inv == nil || inv.UserID != userID {
		return errs.New(errs.CodePLTNotFound, "账单不存在")
	}
	return nil
}
