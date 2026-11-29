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
//   - 返回本地支付记录（含 spec 必填的 `payment_no`）；
//   - **主动查询回补**（C-BIL-015，2026-11-29 接通）：若注入了
//     `PaymentGatewayQuerier`，对**仍是 pending** 的支付单向网关问一次；
//     网关确认已付则触发入账，把回调丢失的那笔补上。
//
// 不做（不伪造）：
//   - 终态（succeeded/cancelled/refunded）不再问网关：它们不会自己变回去，
//     多问一次既浪费配额，也可能把已退款单问成旧结果的 succeeded；
//   - 未验签的查询结果**不触发入账**（M-39）：易支付的查询接口不保证带签名，
//     这类响应只能展示、不能作为资金依据（`YipayClient.Query` 已把未验签的
//     succeeded 降级为 pending）。
//
// # 归属口径
//
// 「支付单不存在」「支付单属于别的账单」「账单属于别人」三种情形
// **统一返回同一个哨兵**，由 handler 映射成 404，不泄露存在性
// （与 `cancel.go` 同一口径；与 `http.go` GET 详情的 403 口径的差异已登记）。

import (
	"context"
	"errors"
	"log/slog"
	"time"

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
	// gateway 可选：注入后对 pending 支付单做主动查询回补。
	//
	// 未注入时行为与以前完全一致（只读本地记录），便于未接网关的部署与测试。
	gateway PaymentGatewayQuerier
	// settle 可选：网关确认已付后的入账入口（按账单类型分流的那个）。
	settle CallbackSettler
	// auditor 可选：查询落审计（C-BIL-014）。
	auditor Auditor
	// canceller 可选：过期 pending 单的作废能力（`PaymentRepository.CancelPending`）。
	canceller PaymentCanceller
	// now 可在测试中替换。
	now func() time.Time
}

// PaymentCanceller 是作废 pending 支付单的最小能力面。
type PaymentCanceller interface {
	CancelPending(ctx context.Context, id uint64) (int64, error)
}

// PaymentQueryRecoveryDeps 是主动查询回补的可选依赖。
//
// 三者必须**同时**提供或同时缺省：只给 querier 而不给 settle 时，
// 查到「已付」也无处入账，等于每次查询都白跑一次网关往返；
// 只给 settle 而没有 querier 则无从得知状态。
type PaymentQueryRecoveryDeps struct {
	Gateway PaymentGatewayQuerier
	Settle  CallbackSettler
	Auditor Auditor
	// Canceller 可选：提供后，过了支付窗口仍 pending 的单会被作废。
	//
	// 不提供也能回补，只是「过期单」会一直挂着并可被复用——
	// 用户可能拿到一个网关侧早已失效的收银台链接。
	Canceller PaymentCanceller
}

// WithRecovery 启用主动查询回补（装配期调用一次）。
func (s *InvoicePaymentQueryService) WithRecovery(deps PaymentQueryRecoveryDeps) error {
	if s == nil {
		return errors.New("billing: 查询服务未初始化")
	}
	if deps.Gateway == nil || deps.Settle == nil || deps.Auditor == nil {
		return errors.New("billing: 查询回补需要 Gateway/Settle/Auditor 三者同时提供")
	}
	s.gateway, s.settle, s.auditor = deps.Gateway, deps.Settle, deps.Auditor
	s.canceller = deps.Canceller
	return nil
}

// NewInvoicePaymentQueryService 构造服务。
func NewInvoicePaymentQueryService(repo InvoicePaymentReader) (*InvoicePaymentQueryService, error) {
	if repo == nil {
		return nil, errors.New("billing: InvoicePaymentReader 不能为 nil")
	}
	return &InvoicePaymentQueryService{repo: repo, now: time.Now}, nil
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

	// 主动查询回补：只在「有网关、且本地仍是 pending」时执行。
	// 失败**不影响**返回值——查询是第一位的用途，回补是尽力而为；
	// 但失败原因要进日志，否则「回调丢了、查询也没补上」会静默丢钱。
	if s.gateway != nil && s.settle != nil && p.Status == PaymentPending {
		if recovered := s.recoverFromGateway(ctx, p); recovered != nil {
			p = recovered
		}
	}
	return p, nil
}

// recoverFromGateway 向网关问一次，已付则直接入账。
//
// 返回入账后的支付记录视图（可能仍为 pending：网关未确认或结果未验签）。
// **任何错误都不上抛**：调用方要的是「查询结果」，而回补是副作用；
// 把回补失败变成 500 会让客户端连本地状态都看不到。
func (s *InvoicePaymentQueryService) recoverFromGateway(ctx context.Context, p *Payment) *Payment {
	if p.GatewayKey == "" {
		// 历史行可能没有 gateway_key：不知道问哪家网关，跳过而不是乱猜。
		return nil
	}
	res, err := s.gateway.Query(ctx, p)
	if err != nil {
		slog.WarnContext(ctx, "主动查询网关失败（本次按本地状态返回）",
			slog.String("payment_no", p.PaymentNo), slog.String("error", err.Error()))
		if auditErr := s.auditor.Record(ctx, "payment.query.failed", "payment", p.ID,
			"网关查询失败: "+err.Error()); auditErr != nil {
			slog.WarnContext(ctx, "查询失败审计写入失败", slog.String("error", auditErr.Error()))
		}
		return nil
	}
	if res == nil || res.Status != PaymentSucceeded {
		// 网关未确认已付：若已过支付窗口，作废这张 pending 单。
		//
		// 为什么要作废：不复用一张网关侧早已失效的收银台链接。用户拿旧链接
		// 付不了款，还会以为「上次的还在」。作废是 CAS（只对 pending 生效），
		// 与回调并发时由状态机兜住——回调先成功则作废命中 0 行。
		if s.canceller != nil && p.Expired(s.now()) && res != nil {
			if rows, cerr := s.canceller.CancelPending(ctx, p.ID); cerr != nil {
				slog.WarnContext(ctx, "作废过期支付单失败（下次查询重试）",
					slog.Uint64("payment_id", p.ID), slog.String("error", cerr.Error()))
			} else if rows > 0 {
				view := *p
				view.Status = PaymentCancelled
				if aerr := s.auditor.Record(ctx, "payment.expired", "payment", p.ID,
					"支付窗口已过期，待支付单已作废"); aerr != nil {
					slog.WarnContext(ctx, "过期作废审计写入失败", slog.String("error", aerr.Error()))
				}
				return &view
			}
		}
		return nil
	}

	// 网关说已付：入账。`settle` 内部按账单类型分流（购买/充值）并做幂等，
	// 因此并发查询或回调同时到达都不会重复加钱。
	if _, serr := s.settle.Settle(ctx, &CallbackSettlementInput{
		OutTradeNo:     p.PaymentNo,
		GatewayTradeNo: res.TradeNo,
		AmountCents:    p.AmountCents,
		PaidAt:         valueOrNow(res.PaidAt),
	}); serr != nil {
		slog.WarnContext(ctx, "主动查询已确认付但入账失败（等待回调/兜底重试）",
			slog.String("payment_no", p.PaymentNo), slog.String("error", serr.Error()))
		if auditErr := s.auditor.Record(ctx, "payment.query.settle_failed", "payment", p.ID,
			"查询确认已付但入账失败: "+serr.Error()); auditErr != nil {
			slog.WarnContext(ctx, "入账失败审计写入失败", slog.String("error", auditErr.Error()))
		}
		return nil
	}
	// 入账已提交：返回值反映最新状态（本地读回一次，避免与实际库不一致）。
	updated, rerr := s.repo.GetPaymentForRead(ctx, p.ID)
	if rerr != nil || updated == nil {
		// 读回失败不影响「已入账」这个事实，返回内存视图即可。
		view := *p
		view.Status = PaymentSucceeded
		if res.TradeNo != "" {
			view.GatewayTradeNo = res.TradeNo
		}
		return &view
	}
	if updated.Status == PaymentPending {
		// 极端情况：入账返回成功但读回仍是 pending（读副本延迟/事务可见性）。
		// 按网关事实展示，但保留本地事实为权威——下次查询仍会走回补。
		view := *updated
		view.Status = PaymentSucceeded
		return &view
	}
	return updated
}

// valueOrNow 取指针时间，nil 时用当前时间。
func valueOrNow(t *time.Time) time.Time {
	if t == nil {
		return time.Now().UTC()
	}
	return *t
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
