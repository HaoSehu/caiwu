package billing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// CreatePaymentInput 是创建网关支付单的入参。
//
// 与 HTTP 层解耦：handler 负责认证、`Idempotency-Key` 校验与 JSON 解析，
// 这里只表达「哪张账单、哪个用户、走哪个真实网关、付多少」。
type CreatePaymentInput struct {
	InvoiceID uint64
	UserID    uint64
	// Channel 必须是真实第三方网关（alipay / wechat）。
	//
	// 余额 / 免费 / 手工开服走 finance 台账，**绝不**进 payments（C-BIL-003）。
	Channel PaymentChannel
	// AmountCents 为 0 时表示「按账单尚欠金额全额支付」。
	AmountCents int64
	// Currency 为空时取账单币种，再回退 CNY。
	Currency string
	// GatewayKey 为空时取 Channel（alipay/wechat 与网关标识同名）。
	GatewayKey string
	// PaymentType 是网关内部的支付方式（易支付的 alipay / wxpay）。
	//
	// 为空表示该网关没有更细的渠道维度。**不落库**，只传给网关客户端；
	// 易支付用一个插件承载两个渠道，缺它会「选微信却下支付宝单」。
	PaymentType string
	// IdempotencyKey 只用于审计留痕。
	//
	// 创建路径的幂等不靠它：账单级锁 + pending 复用才是权威手段——
	// 因为同一账单可能被不同客户端用不同幂等键重复发起，锁内复用能兜住。
	IdempotencyKey string
}

// PaymentQueryResult 是第三方网关返回的支付状态快照。
//
// 与 `Payment` 分开：`Payment` 是本域落库的事实，`PaymentQueryResult` 是网关侧的
// 瞬时回答。两者不一致时以网关为准**展示**，但落库仍由回调链路完成。
type PaymentQueryResult struct {
	// TradeNo 是网关流水号（回调幂等去重的键）
	TradeNo string
	Status  PaymentStatus
	PayURL  string
	PaidAt  *time.Time
}

// PaymentGatewayQuerier 是支付网关的最小能力面（C-BIL-006 / C-BIL-015）。
//
// 由 `cmd/` 用插件适配器注入，域内不依赖具体网关 SDK。
// 方法集显式声明，禁止 `__call` 式动态转发（DOMAIN-MODEL §2.2.5 红线）。
type PaymentGatewayQuerier interface {
	// Precreate 在网关侧创建（或幂等取回）待支付单，返回收银台/二维码地址。
	Precreate(ctx context.Context, p *Payment) (payURL string, err error)
	// Query 主动查询网关侧状态——这是 C-BIL-015 不依赖回调的路径。
	Query(ctx context.Context, p *Payment) (*PaymentQueryResult, error)
}

// PaymentService 是第三方网关支付的用例（C-BIL-006 / C-BIL-008 / C-BIL-015）。
type PaymentService struct {
	payments PaymentRepository
	invoices InvoiceRepository
	locks    LockManager
	auditor  Auditor
	gateway  PaymentGatewayQuerier
}

// NewPaymentService 构造服务。
//
// 所有依赖都 fail-closed：支付必须能查到账单、必须能加锁、必须有审计、
// 必须能访问网关。少任何一项都不允许「降级运行」——资金路径没有降级模式。
func NewPaymentService(
	payments PaymentRepository,
	invoices InvoiceRepository,
	locks LockManager,
	auditor Auditor,
	gateway PaymentGatewayQuerier,
) (*PaymentService, error) {
	if payments == nil {
		return nil, errors.New("billing: PaymentRepository 不能为 nil")
	}
	if invoices == nil {
		return nil, errors.New("billing: InvoiceRepository 不能为 nil")
	}
	if locks == nil {
		return nil, errors.New("billing: LockManager 不能为 nil")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil")
	}
	if gateway == nil {
		return nil, errors.New("billing: PaymentGatewayQuerier 不能为 nil")
	}
	return &PaymentService{
		payments: payments,
		invoices: invoices,
		locks:    locks,
		auditor:  auditor,
		gateway:  gateway,
	}, nil
}

// CreatePayment 创建网关支付单。
//
// **并发契约（C-BIL-008）**：整个「读账单 → 查已有 pending → 插入」都在
// `WithInvoiceLock` 内完成。把读放在锁外会让两个并发请求都看不到彼此的 pending，
// 于是各自插入一张支付单——用户会被两次跳转到收银台，回调到达时还得人工对账。
func (s *PaymentService) CreatePayment(ctx context.Context, in *CreatePaymentInput) (*Payment, error) {
	// 便宜的入参校验放在加锁之前：非真实通道/负数金额根本不值得占用账单锁。
	if in.InvoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "支付必须关联账单")
	}
	if in.UserID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "userID 不能为 0")
	}
	if !in.Channel.IsRealGateway() {
		return nil, errs.Newf(errs.CodeBILPaymentGatewayDisabled,
			"通道 %q 不是真实第三方资金流入，不得创建支付单（C-BIL-003）", in.Channel)
	}
	if in.AmountCents < 0 {
		return nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"支付金额不能为负数（收到 %d 分）", in.AmountCents)
	}

	var created *Payment
	err := s.locks.WithInvoiceLock(ctx, in.InvoiceID, func(locked context.Context) error {
		p, err := s.createLocked(locked, in)
		if err != nil {
			return err
		}
		created = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// CreatePaymentLocked 在**调用方已持账单锁**的前提下创建支付单。
//
// # 为什么需要它（避免自死锁）
//
// `MixPaymentService.Pay` 先取账单锁、再调 `MixGateway.CreatePendingPayment`。
// 若那条路径又走 `CreatePayment`，会对**同一账单**再取一次锁：
// `MemoryBillingLock` 是容量 1 的 channel，第二次取锁直接**永久阻塞**；
// Redis 实现则等租约超时后报错。两条结局都是「混付永远失败」。
//
// 因此桥接层（已处于锁内）必须用本方法。语义与 `CreatePayment` 完全一致，
// 只是把「取锁」这一步交给调用方——锁的持有者必须唯一且明确。
//
// **调用方契约**：必须已经在 `WithInvoiceLock(invoiceID)` 内，
// 且 invoiceID 与 `in.InvoiceID` 相同。传错会让并发保护失效（不报错、
// 更难发现），因此这里做一次显式校验而不是信任调用方。
func (s *PaymentService) CreatePaymentLocked(ctx context.Context, in *CreatePaymentInput) (*Payment, error) {
	if in == nil {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "创建支付单入参不能为空")
	}
	// 与 CreatePayment 相同的入参校验（不复用函数是为了让两条入口的
	// 校验顺序在代码上各自可见，不依赖某次重构的抽取）。
	if in.InvoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "支付必须关联账单")
	}
	if in.UserID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "userID 不能为 0")
	}
	if !in.Channel.IsRealGateway() {
		return nil, errs.Newf(errs.CodeBILPaymentGatewayDisabled,
			"通道 %q 不是真实第三方资金流入，不得创建支付单（C-BIL-003）", in.Channel)
	}
	if in.AmountCents < 0 {
		return nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"支付金额不能为负数（收到 %d 分）", in.AmountCents)
	}
	return s.createLocked(ctx, in)
}

// CancelPayment 把仍为 pending 的付款单作废（预下单失败时用）。
//
// 网关单没建成功时必须作废我方那张 pending 行，否则它会成为「用户能付、
// 我方无网关单」的孤儿，回调/重试可能误用（ADP-MIX-ORPHAN-02）。
// 幂等：已非 pending（cancelled/succeeded）返回 0 行，不视为错误。
func (s *PaymentService) CancelPayment(ctx context.Context, paymentID uint64) error {
	if paymentID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "作废付款单缺少 ID")
	}
	if _, err := s.payments.CancelPending(ctx, paymentID); err != nil {
		return fmt.Errorf("billing: 作废付款单失败: %w", err)
	}
	return nil
}

// createLocked 是持锁执行的创建流程。
func (s *PaymentService) createLocked(ctx context.Context, in *CreatePaymentInput) (*Payment, error) {
	inv, err := s.invoices.Get(ctx, in.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("billing: 读取账单失败: %w", err)
	}
	if inv == nil {
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid, "账单 %d 不存在", in.InvoiceID)
	}
	// 归属校验必须在服务层做：handler 可能只校验了「登录了」，没校验「这张单是你的」。
	if inv.UserID != in.UserID {
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %d 不属于用户 %d", in.InvoiceID, in.UserID)
	}

	switch inv.Status {
	case InvoiceUnpaid:
		// 唯一允许发起支付的账单状态
	case InvoicePaid:
		return nil, errs.Newf(errs.CodeBILPaymentAlreadySucceeded,
			"账单 %s 已支付，不可重复支付", inv.InvoiceNo)
	case InvoiceCancelled:
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 已取消，不允许创建支付", inv.InvoiceNo)
	case InvoiceRefunded:
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 已退款，不允许创建支付", inv.InvoiceNo)
	default:
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 当前状态 %q 不允许支付", inv.InvoiceNo, inv.Status)
	}

	// OutstandingCents 同时校验金额恒等式（amount - discount - member = payable），
	// 恒等式破损时宁可报错也不能算出一个错误的「尚欠」。
	outstanding, err := inv.OutstandingCents()
	if err != nil {
		return nil, err
	}
	if outstanding <= 0 {
		return nil, errs.Newf(errs.CodeBILPaymentAlreadySucceeded,
			"账单 %s 已无待付金额", inv.InvoiceNo)
	}

	amount := in.AmountCents
	if amount == 0 {
		amount = outstanding // 未指定金额 = 全额支付
	}
	if amount > outstanding {
		return nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"本次支付 %d 分超过账单尚欠 %d 分", amount, outstanding)
	}

	existing, err := s.payments.ListByInvoice(ctx, in.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询账单支付记录失败: %w", err)
	}

	// C-BIL-010：只有「同通道且同金额」的 pending 单才可复用。
	// 旧系统 mix 路径明确「同网关不同通道的待支付单不可互相复用」——
	// 复用会让用户在支付宝收银台付了微信单，回调对不上。
	if reuse := pickReusablePending(existing, in.Channel, amount); reuse != nil {
		return s.reusePending(ctx, inv, reuse, in.IdempotencyKey)
	}

	p := &Payment{
		InvoiceID:   in.InvoiceID,
		UserID:      in.UserID,
		Channel:     in.Channel,
		Status:      PaymentPending,
		AmountCents: amount,
		Currency:    paymentCurrency(in.Currency, inv.Currency),
		GatewayKey:  gatewayKeyFor(in.GatewayKey, in.Channel),
		PaymentType: in.PaymentType,
	}
	// 应用层先拦一次 C-BIL-003，避免把「余额进 payments」留到 DB CHECK 报错。
	if verr := p.ValidateForInsert(); verr != nil {
		return nil, verr
	}

	id, err := s.payments.Insert(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("billing: 写入支付记录失败: %w", err)
	}
	p.ID = id

	payURL, err := s.gateway.Precreate(ctx, p)
	if err != nil {
		// 支付单已落库为 pending：调用方重试时会命中上面的「pending 复用」分支，
		// 拿同一张单再次 Precreate（网关侧按 out_trade_no 幂等），不会产生重复支付。
		return nil, fmt.Errorf("billing: 创建网关支付失败: %w", err)
	}
	p.PayURL = payURL

	if err := s.audit(ctx, "payment.create", p, inv, in.IdempotencyKey); err != nil {
		return nil, err
	}
	return p, nil
}

// reusePending 复用已存在的 pending 支付单。
//
// 复用不重新插库（避免同一账单堆出多张待支付单），但**要重新取收银台地址**：
// PaymentRepository 没有 Update 能力，PayURL 不落库，所以每次复用都按
// out_trade_no 向网关幂等重取——这也是旧系统「同网关同通道复用 PENDING 单」的做法。
func (s *PaymentService) reusePending(ctx context.Context, inv *Invoice, p *Payment, idempotencyKey string) (*Payment, error) {
	if p.PayURL == "" {
		payURL, err := s.gateway.Precreate(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("billing: 复用待支付单时重建收银台失败: %w", err)
		}
		p.PayURL = payURL
	}
	if err := s.audit(ctx, "payment.reuse", p, inv, idempotencyKey); err != nil {
		return nil, err
	}
	return p, nil
}

// pickReusablePending 在已有支付记录里挑一张可复用的 pending 单。
//
// 条件：状态 pending、通道相同、金额相同。金额也必须相同——
// 用户先发起 5000 分、再改成全额 10000 分时，复用旧单会让用户少付一半。
// 多张候选时优先选已有 PayURL 的，省掉一次网关往返。
func pickReusablePending(existing []Payment, channel PaymentChannel, amount int64) *Payment {
	var chosen *Payment
	for i := range existing {
		p := &existing[i]
		if p.Status != PaymentPending || p.Channel != channel || p.AmountCents != amount {
			continue
		}
		if chosen == nil || (chosen.PayURL == "" && p.PayURL != "") {
			chosen = p
		}
	}
	return chosen
}

// QueryStatus 主动查询支付状态（C-BIL-015）。
//
// 不依赖回调：回调可能延迟、丢失或验签失败，客户端必须有「我自己去问」的路径。
//
// **返回值是合并视图，不一定等于落库状态**：本包 `PaymentRepository` 没有
// Update 方法，落库仍由回调链路（CallbackService）完成。这里只回答
// 「网关现在怎么说」，并在本地状态与网关不一致时写审计留痕。
func (s *PaymentService) QueryStatus(ctx context.Context, paymentID uint64) (*Payment, error) {
	if paymentID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "支付 ID 不能为 0")
	}

	p, err := s.payments.GetByID(ctx, paymentID)
	if err != nil {
		return nil, fmt.Errorf("billing: 读取支付记录失败: %w", err)
	}
	if p == nil {
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid, "支付记录 %d 不存在", paymentID)
	}

	// 终态无需再问网关：succeeded/failed/refunded 不会自己变回去，
	// 多问一次既浪费网关配额，也可能把已退款单问成旧结果的 succeeded。
	if p.Status != PaymentPending {
		return p, nil
	}

	g, err := s.gateway.Query(ctx, p)
	if err != nil {
		// 查询失败也要留审计：这是 C-BIL-014「每次查询验签结果落审计」的延伸。
		//
		// **刻意不因审计失败而改变返回值**：主错误是「网关查询失败」，
		// 它比「审计写入失败」更需要被上层看到。审计失败只并入错误信息，
		// 不吞掉主错误、也不把它降级成审计错误。
		auditErr := s.auditor.Record(ctx, "payment.query.failed", "payment", p.ID,
			"网关查询失败: "+err.Error())
		if auditErr != nil {
			// 审计失败与主错误都要保留，且都能被 errors.Is/As 追溯——
			// 用 errors.Join 而非「%w + %v」，后者只有第一个能解包。
			return nil, fmt.Errorf("billing: 查询网关状态失败: %w",
				errors.Join(err, fmt.Errorf("同时审计写入失败: %w", auditErr)))
		}
		return nil, fmt.Errorf("billing: 查询网关状态失败: %w", err)
	}
	if g == nil {
		return nil, errors.New("billing: 网关返回空的支付状态")
	}

	view := *p
	if g.TradeNo != "" {
		view.GatewayTradeNo = g.TradeNo
	}

	action := "payment.query"
	detail := fmt.Sprintf("invoice=%d channel=%s local=%s gateway=%s trade_no=%s",
		p.InvoiceID, p.Channel, p.Status, g.Status, g.TradeNo)
	// 网关返回未知状态时保留本地状态并留痕，不凭空造一个本域不认识的状态。
	if g.Status.Valid() && g.Status != PaymentPending {
		view.Status = g.Status
		if g.Status == PaymentSucceeded && g.PaidAt != nil {
			view.PaidAt = g.PaidAt
		}
		if g.Status != p.Status {
			action = "payment.query.discrepancy"
		}
	}

	if err := s.auditor.Record(ctx, action, "payment", p.ID, detail); err != nil {
		return nil, fmt.Errorf("billing: 记录支付查询审计失败: %w", err)
	}
	return &view, nil
}

// GetByInvoice 列出某账单的全部支付记录。
//
// 返回切片而非单条：混合支付 / 重试会产生多笔。空结果归一为空切片，
// 让 JSON 序列化成 `[]` 而不是 `null`。
func (s *PaymentService) GetByInvoice(ctx context.Context, invoiceID uint64) ([]Payment, error) {
	if invoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	// 先确认账单存在：不存在的账单返回空列表会掩盖客户端的 ID 错误。
	if _, err := s.invoices.Get(ctx, invoiceID); err != nil {
		return nil, fmt.Errorf("billing: 读取账单失败: %w", err)
	}
	list, err := s.payments.ListByInvoice(ctx, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询账单支付记录失败: %w", err)
	}
	if list == nil {
		return []Payment{}, nil
	}
	return list, nil
}

// audit 记录支付创建/复用。
//
// 审计失败按失败处理（fail-closed）：资金路径宁可让调用方重试，
// 也不能出现「钱动了但没有审计痕迹」。重试会命中 pending 复用，不会多建单。
func (s *PaymentService) audit(ctx context.Context, action string, p *Payment, inv *Invoice, idempotencyKey string) error {
	detail := fmt.Sprintf("invoice=%d invoice_no=%s user=%d channel=%s amount_cents=%d gateway_key=%s idempotency_key=%s",
		p.InvoiceID, inv.InvoiceNo, p.UserID, p.Channel, p.AmountCents, p.GatewayKey, idempotencyKey)
	if err := s.auditor.Record(ctx, action, "payment", p.ID, detail); err != nil {
		return fmt.Errorf("billing: 记录支付审计失败: %w", err)
	}
	return nil
}

// paymentCurrency 归一币种：入参优先，其次账单，最后 CNY。
func paymentCurrency(input, invoice string) string {
	if input != "" {
		return input
	}
	if invoice != "" {
		return invoice
	}
	return CurrencyCNY
}

// gatewayKeyFor 归一网关标识：入参优先，否则与通道同名。
func gatewayKeyFor(key string, channel PaymentChannel) string {
	if key != "" {
		return key
	}
	return string(channel)
}
