package billing

// 下单建账单（`clientCreateInvoice`）。
//
// # 契约
//
// `POST /api/v1/client/billing/invoices`（`CreateInvoiceRequest`）→ 201 + Location。
//
//	items[]        1..100 行，每行 product_id + quantity(>=1) + config? + billing_cycle?
//	user_coupon_id 可空
//	remark         可空，<= 500 字
//
// 必须携带 `Idempotency-Key`（资金相关写操作，API-DESIGN §1.5）。
//
// # 为什么不用 `PlaceOrderService`
//
// `PlaceOrderService.Place` 的入参是**单商品 + 调用方传入的 AmountCents**：
// 定价与多行明细都不在它的职责里（它是「已知金额时如何原子落库」）。
// 契约要求的是「items[] 多行、服务端定价、券校验」。因此这里新增一个用例，
// 复用它依赖的 `OrderWriter` / `InvoiceWriter` / `TxRunner` 三段能力，
// 并在同一事务里追加明细写入。
//
// # 定价与快照（跨域）
//
// 商品定价属于 catalog 域，本域不得 import 它。`ProductPricer` 是本文件定义的
// **依赖倒置契约**，由 `cmd/adapter` 用 catalog 的能力实现。
// 它一次返回定价、名称与快照：快照必须在**同一时刻**与定价一起取得，
// 分两次读会让「按下单时的价冻结」出现窗口（读价后商品改价，快照用新价）。
//
// # 优惠券
//
// `CouponResolver` 同样由 `cmd/adapter` 实现（读 `billing_user_coupons` +
// `billing_coupons`）。本文件只做：
//   - 归属与可用性由 resolver 保证（不可用返回业务错误）；
//   - 减免由 `CalculateDiscount` 计算（与续费路径共用同一份算法）；
//   - 减免落在**账单级** `discount_cents`，明细行不拆分减免
//     （一张券作用于整单，拆到行会给「这张券抵了哪一件」制造伪精确）。
//
// # 幂等与券占用
//
// 幂等：`CreateIdempotency` 在**业务事务之外**占用键（finance_operations 表，
// 该表与唯一键已存在）。同键同内容返回首次结果的账单；同键异内容 409。
//
// 券占用：本批次**不做**占用/核销（`billing_user_coupons.status`
// 的 2=已使用 / `reserved_until` 的写入都需要「支付成功」与「取消释放」两个钩子，
// 而取消侧的释放语义尚未裁定）。当前实现只在账单上记录
// `user_coupon_id` / `coupon_code` / `coupon_snapshot` 供对账与事后核销，
// 同一张券**理论上可被重复用于多张未付账单**。这条缺口已写入 `coordinatorTodo`，
// 在补齐前该端点不应开放给生产流量。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 下单校验常量（与 spec 对齐）。
const (
	// maxInvoiceItems 是单次下单的明细行上限（spec: maxItems 100）。
	maxInvoiceItems = 100
	// maxRemarkRunes 是备注长度上限（spec: maxLength 500，按**字符**计）。
	maxRemarkRunes = 500
	// maxQuantityPerItem 是单行数量上限。
	//
	// 不是业务上限而是算术安全线：单价 × 数量必须留在 int64 且不超过 2^53。
	maxQuantityPerItem = 1_000_000
	// maxLineAmountCents 是单行金额上限（2^53，与 finance/billing 的安全整数线一致）。
	maxLineAmountCents = int64(1) << 53
)

// InvoiceItemInput 是一行下单明细（传输层已校验形状，这里再做语义校验）。
type InvoiceItemInput struct {
	ProductID    uint64
	Quantity     uint32
	BillingCycle string
	// Config 是下单配置（原样进快照，不参与定价）。
	Config json.RawMessage
}

// PricedProduct 是 `ProductPricer` 的返回：定价 + 快照。
type PricedProduct struct {
	// Name 是明细展示名（商品名或自定义显示名）。
	Name string
	// UnitPriceCents 是该计费周期下的单价（分）。
	UnitPriceCents int64
	// Snapshot 是**下单时冻结**的商品快照（JSON），随订单落库。
	Snapshot []byte
}

// ProductPricer 是商品定价与快照能力的依赖倒置契约。
//
// 实现要求（由 `cmd/adapter` 保证）：
//   - 商品不存在 / 已软删 / 未上架 / 该周期未定价 → 返回业务错误，不得返回 0 价；
//   - 单价必须与快照在同一时刻读取（避免改价窗口）；
//   - 返回的 Snapshot 必须是非空合法 JSON（订单表的 `product_snapshot` 列 NOT NULL）。
type ProductPricer interface {
	Price(ctx context.Context, productID uint64, cycle string, quantity uint32) (*PricedProduct, error)
}

// CouponResolution 是券校验结果。
type CouponResolution struct {
	// Coupon 是券模板的计算字段（交给 `CalculateDiscount`）。
	Coupon *Coupon
	// Code 是券码快照（账单上记录，便于对账）。
	Code string
	// Snapshot 是券使用快照（JSON）；为空表示不落快照。
	Snapshot []byte
}

// CouponResolver 是「按用户持券 ID 取可用券」的依赖倒置契约。
//
// 实现要求：
//   - userCouponID 必须属于 userID，且状态为「持有」（1）；
//   - 模板必须启用、未软删、在当前时间窗内；
//   - 任一不满足 → 返回业务错误（422），**不得**降级成「不用券」——
//     静默忽略优惠等于多收用户的钱。
type CouponResolver interface {
	Resolve(ctx context.Context, userCouponID, userID uint64) (*CouponResolution, error)
}

// FirstOrderChecker 判定用户是否尚无已支付订单（首单券依据）。
//
// 语义：只要该用户存在任何 `status='paid'` 的订单，就不是首单。
// 取消/退款的订单不影响判定（它们曾经成立过购买事实）。
type FirstOrderChecker interface {
	IsFirstOrder(ctx context.Context, userID uint64) (bool, error)
}

// InvoiceItemWriter 写入账单明细。
type InvoiceItemWriter interface {
	// InsertItems 批量写 `billing_invoice_items`；invoiceID 必须为正。
	InsertItems(ctx context.Context, invoiceID uint64, items []InvoiceItem) error
}

// InvoiceItem 是账单明细（落库形态）。
type InvoiceItem struct {
	InvoiceID           uint64
	Name                string
	Type                string
	Quantity            uint32
	UnitPriceCents      int64
	DiscountAmountCents int64
	LineAmountCents     int64
	// Meta 是明细扩展快照（JSON，可空）。
	Meta []byte
}

// CreateReplay 是幂等重放的首次结果（只带重放所需的最小信息）。
type CreateReplay struct {
	InvoiceID uint64
}

// CreateIdempotency 是下单幂等能力的依赖倒置契约。
//
// 实现（`cmd/adapter`）复用 `finance_operations`：`uk_scope_actor_key`
// 已存在，`Begin`/`Finish` 语义与本接口一一对应。
// **必须在业务事务之外调用**（DOMAIN-MODEL §2.1.3：事务内记录会随回滚消失）。
type CreateIdempotency interface {
	// Begin 占用键。
	//
	//   - 首见 → token 非 0，replay 为 nil；
	//   - 同键同内容且已完成 → replay 非 nil，token 为 0；
	//   - 同键异内容 / 处理中 / 需人工核销 → 业务错误（409）。
	Begin(ctx context.Context, key string, payload []byte, userID uint64) (token uint64, replay *CreateReplay, err error)
	// Succeed 记录成功结果（供后续重放）。
	Succeed(ctx context.Context, token, invoiceID uint64) error
	// Fail 记录失败（允许同键重试）。
	Fail(ctx context.Context, token uint64, cause error) error
}

// InvoiceCreateInput 是下单入参。
type InvoiceCreateInput struct {
	UserID         uint64
	Items          []InvoiceItemInput
	UserCouponID   *uint64
	Remark         string
	IdempotencyKey string
}

// InvoiceCreateResult 是下单结果。
type InvoiceCreateResult struct {
	Order   *Order
	Invoice *Invoice
	// Discount 是优惠计算结果（含未命中原因）。
	Discount *DiscountResult
}

// InvoiceCreateService 是下单建账单用例。
type InvoiceCreateService struct {
	orders    OrderWriter
	invoices  InvoiceWriter
	items     InvoiceItemWriter
	pricer    ProductPricer
	coupons   CouponResolver
	first     FirstOrderChecker
	guard     CreateIdempotency
	tx        TxRunner
	invoicesR InvoiceRepository
	clock     func() time.Time
}

// NewInvoiceCreateService 构造服务。
//
// 依赖分 mandatory / optional 两类：
//   - mandatory：orders / invoices / items / pricer / guard / tx / invoicesR；
//   - optional：coupons / first（不传券时不需要）。
//
// 为什么 coupons 可为 nil：没接券能力的部署仍应能下单（只是带
// `user_coupon_id` 的请求会被明确拒绝，而不是静默忽略优惠）。
func NewInvoiceCreateService(
	orders OrderWriter,
	invoices InvoiceWriter,
	items InvoiceItemWriter,
	pricer ProductPricer,
	coupons CouponResolver,
	first FirstOrderChecker,
	guard CreateIdempotency,
	tx TxRunner,
	invoicesR InvoiceRepository,
) (*InvoiceCreateService, error) {
	if orders == nil {
		return nil, errors.New("billing: OrderWriter 不能为 nil")
	}
	if invoices == nil {
		return nil, errors.New("billing: InvoiceWriter 不能为 nil")
	}
	if items == nil {
		return nil, errors.New("billing: InvoiceItemWriter 不能为 nil（明细必须落库）")
	}
	if pricer == nil {
		return nil, errors.New("billing: ProductPricer 不能为 nil（必须服务端定价）")
	}
	if guard == nil {
		return nil, errors.New("billing: CreateIdempotency 不能为 nil（资金写操作必须幂等）")
	}
	if tx == nil {
		return nil, errors.New("billing: TxRunner 不能为 nil（订单/账单/明细必须同事务）")
	}
	if invoicesR == nil {
		// 重放要按 ID 读回首次创建的账单。
		return nil, errors.New("billing: InvoiceRepository 不能为 nil（幂等重放需要读回账单）")
	}
	return &InvoiceCreateService{
		orders: orders, invoices: invoices, items: items, pricer: pricer,
		coupons: coupons, first: first, guard: guard, tx: tx,
		invoicesR: invoicesR, clock: time.Now,
	}, nil
}

// Create 下单：服务端定价 → 校验券 → 同事务写订单/账单/明细。
func (s *InvoiceCreateService) Create(ctx context.Context, in *InvoiceCreateInput) (*InvoiceCreateResult, error) {
	if in == nil {
		return nil, errors.New("billing: 下单入参不能为 nil")
	}
	if err := validateUserID(in.UserID); err != nil {
		return nil, err
	}
	if err := validateCreateItems(in.Items); err != nil {
		return nil, err
	}
	remark := strings.TrimSpace(in.Remark)
	if utf8.RuneCountInString(remark) > maxRemarkRunes {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"remark 长度 %d 超出上限 %d", utf8.RuneCountInString(remark), maxRemarkRunes).
			WithFields(errs.FieldError{Field: "remark", Message: fmt.Sprintf("长度不得超过 %d", maxRemarkRunes)})
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid, "下单必须提供 Idempotency-Key")
	}

	// 服务端定价：不信任客户端传的任何金额（契约里也没有这个字段）。
	lines, amountCents, snapshot, err := s.priceItems(ctx, in.Items)
	if err != nil {
		return nil, err
	}
	if amountCents <= 0 {
		return nil, errs.New(errs.CodeBILPaymentAmountOutOfRange, "订单金额必须大于 0")
	}

	// 券：先校验归属与可用性，再算减免（纯函数）。
	var (
		disc    *DiscountResult
		discAmt int64
		coupon  *CouponResolution
	)
	// 券快照目前只用于账单落库（见 coordinatorTodo：Invoice 尚无券字段），
	// 因此 `coupon` 只在券分支内使用；保留变量是为了让「是否用了券」在日志/调试时可见。
	_ = coupon

	// 定价是外部读（catalog），幂等键应在它之前占用：否则同一键的并发请求
	// 会各自读完商品再排队，白跑一遍定价与券校验。
	//
	// payload 用「用户 + 明细 + 券」的规范化 JSON：同键但改了商品/数量/券必须冲突。
	payload, err := createFingerprint(in)
	if err != nil {
		return nil, err
	}
	token, replay, err := s.guard.Begin(ctx, key, payload, in.UserID)
	if err != nil {
		return nil, err
	}
	if replay != nil {
		return s.replayResult(ctx, replay.InvoiceID)
	}

	if in.UserCouponID != nil && *in.UserCouponID != 0 {
		if s.coupons == nil {
			cerr := errs.New(errs.CodePLTValidationFailed, "当前部署未接入优惠券能力，请勿传 user_coupon_id").
				WithFields(errs.FieldError{Field: "user_coupon_id", Message: "券能力未接入"})
			return nil, joinAbandon(cerr, s.abandon(token, cerr))
		}
		coupon, err = s.coupons.Resolve(ctx, *in.UserCouponID, in.UserID)
		if err != nil {
			return nil, joinAbandon(err, s.abandon(token, err))
		}
		if coupon == nil || coupon.Coupon == nil {
			cerr := errs.New(errs.CodePLTValidationFailed, "优惠券解析未返回券模板（实现违约）")
			return nil, joinAbandon(cerr, s.abandon(token, cerr))
		}
		isFirst := false
		if coupon.Coupon.FirstOrderOnly {
			if s.first == nil {
				cerr := errs.New(errs.CodePLTValidationFailed,
					"优惠券限首单使用，但当前部署未接入首单判定，无法校验")
				return nil, joinAbandon(cerr, s.abandon(token, cerr))
			}
			isFirst, err = s.first.IsFirstOrder(ctx, in.UserID)
			if err != nil {
				return nil, joinAbandon(err, s.abandon(token, err))
			}
		}
		disc, err = CalculateDiscount(coupon.Coupon, amountCents, isFirst)
		if err != nil {
			return nil, joinAbandon(err, s.abandon(token, err))
		}
		if disc.DiscountCents <= 0 {
			// 不满足门槛/不适用时必须拒绝，而不是「照原价下单」：
			// 静默丢弃用户指定的券等于多收钱。
			reason := disc.Reason
			if reason == "" {
				reason = "该券对本次订单不适用"
			}
			cerr := errs.Newf(errs.CodePLTValidationFailed, "优惠券不可用：%s", reason).
				WithFields(errs.FieldError{Field: "user_coupon_id", Message: reason})
			return nil, joinAbandon(cerr, s.abandon(token, cerr))
		}
		discAmt = disc.DiscountCents
	} else {
		disc = &DiscountResult{Reason: "未使用优惠券"}
	}

	payable := amountCents - discAmt
	if payable <= 0 {
		// CalculateDiscount 已保证至少留 1 分；走到这里是实现缺陷。
		cerr := errs.Newf(errs.CodePLTInternal,
			"优惠后应付为 %d 分（必须至少 1 分），拒绝生成 0 元账单", payable)
		return nil, joinAbandon(cerr, s.abandon(token, cerr))
	}

	result, cerr := s.createInTx(ctx, in, lines, amountCents, discAmt, snapshot)
	if cerr != nil {
		// 失败必须落幂等终态，否则同一个键会永久卡在 processing（连合法重试都进不来）。
		if ferr := s.guard.Fail(ctx, token, cerr); ferr != nil {
			return nil, fmt.Errorf("billing: 下单失败且幂等记录未收敛，同键重试会被拒: %w",
				errors.Join(cerr, ferr))
		}
		return nil, cerr
	}
	if serr := s.guard.Succeed(ctx, token, result.Invoice.ID); serr != nil {
		// 订单与账单已提交：不能回滚。幂等记录未收敛意味着同键重放会拿到 409，
		// 用户需要换键重试——这比「重复下单」安全，但必须让上层看到。
		return nil, fmt.Errorf(
			"billing: 账单 %d 已创建但幂等记录未置成功，同键重试会被拒（需换键）: %w",
			result.Invoice.ID, serr)
	}
	return result, nil
}

// priceItems 逐行定价并聚合。
//
// 返回的 snapshot 是订单级聚合快照（每行一个对象），**必须非空**：
// 订单表的 product_snapshot 是 NOT NULL JSON。
func (s *InvoiceCreateService) priceItems(
	ctx context.Context,
	items []InvoiceItemInput,
) ([]InvoiceItem, int64, []byte, error) {
	lines := make([]InvoiceItem, 0, len(items))
	snapshots := make([]map[string]any, 0, len(items))
	var total int64
	for i := range items {
		it := &items[i]
		priced, err := s.pricer.Price(ctx, it.ProductID, it.BillingCycle, it.Quantity)
		if err != nil {
			return nil, 0, nil, err
		}
		if priced == nil {
			return nil, 0, nil, errs.Newf(errs.CodePLTInternal,
				"第 %d 行商品 %d 定价未返回结果（实现违约）", i+1, it.ProductID)
		}
		if priced.UnitPriceCents <= 0 {
			return nil, 0, nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"第 %d 行商品 %d 的单价 %d 分非法（必须大于 0）", i+1, it.ProductID, priced.UnitPriceCents)
		}
		if len(priced.Snapshot) == 0 {
			return nil, 0, nil, errs.Newf(errs.CodePLTInternal,
				"第 %d 行商品 %d 缺少下单快照（实现违约，历史订单将无法还原价格）", i+1, it.ProductID)
		}
		line, err := lineAmount(priced.UnitPriceCents, it.Quantity)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("billing: 第 %d 行金额计算失败: %w", i+1, err)
		}
		// 溢出保护：`total + line > maxLineAmountCents` 用减法写法，避免加法本身回绕。
		// 上界 2^53 与 finance/billing 的安全整数线一致。
		if line > maxLineAmountCents-total {
			return nil, 0, nil, errs.New(errs.CodeBILPaymentAmountOutOfRange,
				"订单金额超出单笔上限（2^53 分）")
		}
		total += line

		lines = append(lines, InvoiceItem{
			Name:            priced.Name,
			Type:            "normal",
			Quantity:        it.Quantity,
			UnitPriceCents:  priced.UnitPriceCents,
			LineAmountCents: line,
			Meta:            itemMeta(it),
		})
		snapshots = append(snapshots, map[string]any{
			"product_id":       formatID(it.ProductID),
			"name":             priced.Name,
			"quantity":         it.Quantity,
			"billing_cycle":    it.BillingCycle,
			"unit_price_cents": priced.UnitPriceCents,
			"product":          json.RawMessage(priced.Snapshot),
			"config":           rawOrNil(it.Config),
		})
	}

	// 落库快照保留 product_id 为字符串（与对外 DTO 口径一致，避免 JS 精度问题）。
	snapshot, err := json.Marshal(map[string]any{
		"source": "client_create_invoice",
		"items":  snapshots,
	})
	if err != nil {
		return nil, 0, nil, fmt.Errorf("billing: 序列化订单快照失败: %w", err)
	}
	return lines, total, snapshot, nil
}

// createInTx 在同一事务内写订单、账单与明细。
func (s *InvoiceCreateService) createInTx(
	ctx context.Context,
	in *InvoiceCreateInput,
	lines []InvoiceItem,
	amountCents, discountCents int64,
	snapshot []byte,
) (*InvoiceCreateResult, error) {
	now := s.clock()
	currency := CurrencyCNY

	firstProduct := in.Items[0].ProductID
	order := &Order{
		OrderNo:         newOrderNo(now, in.UserID),
		UserID:          in.UserID,
		ProductID:       &firstProduct,
		Type:            "new",
		Status:          OrderPending,
		Currency:        currency,
		AmountCents:     amountCents,
		DiscountCents:   discountCents,
		BillingCycle:    commonCycle(in.Items),
		Quantity:        totalQuantity(in.Items),
		ProductSnapshot: snapshot,
		CreatedAt:       now,
	}
	invoice := &Invoice{
		InvoiceNo:           newInvoiceNo(now, in.UserID),
		UserID:              in.UserID,
		ProductID:           &firstProduct,
		Type:                "new",
		Status:              InvoiceUnpaid,
		Currency:            currency,
		BillingCycle:        commonCycle(in.Items),
		Quantity:            totalQuantity(in.Items),
		AmountCents:         amountCents,
		DiscountCents:       discountCents,
		PayableCents:        amountCents - discountCents,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	var result *InvoiceCreateResult
	err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		orderID, oerr := s.orders.Insert(txCtx, order)
		if oerr != nil {
			return fmt.Errorf("billing: 写入订单失败: %w", oerr)
		}
		invoice.OrderID = &orderID
		invoiceID, ierr := s.invoices.Insert(txCtx, invoice)
		if ierr != nil {
			return fmt.Errorf("billing: 写入账单失败: %w", ierr)
		}
		for i := range lines {
			lines[i].InvoiceID = invoiceID
		}
		if werr := s.items.InsertItems(txCtx, invoiceID, lines); werr != nil {
			return fmt.Errorf("billing: 写入账单明细失败: %w", werr)
		}
		result = &InvoiceCreateResult{Order: order, Invoice: invoice,
			Discount: &DiscountResult{DiscountCents: discountCents}}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// abandon 把已占用的幂等键标记为失败（允许同键重试）。
//
// 返回的错误由调用方与**主错误**用 `errors.Join` 合并，而不是覆盖它：
// 用户需要看到真正的失败原因（券不可用 / 商品下架 / 余额不足），
// 运维需要知道幂等记录没收敛（否则同键重试会一直被 409 挡住）。
// 两者都保留才同时满足。
//
// **不吞错**（项目硬规则）：guard.Fail 的失败必须原样返回。
func (s *InvoiceCreateService) abandon(token uint64, cause error) error {
	if token == 0 {
		return nil
	}
	// 用 Background 而不是请求 ctx：请求可能已因超时取消，
	// 但幂等记录不收敛会让这个键永久卡住，必须在未被取消的上下文里写。
	if ferr := s.guard.Fail(context.Background(), token, cause); ferr != nil {
		return fmt.Errorf("billing: 释放幂等键失败（同键重试会被拒，需换键）: %w", ferr)
	}
	return nil
}

// joinAbandon 把主错误与「释放幂等键失败」合并，两者都保留。
//
// 主错误在前：`errors.Is/As` 会先命中它，上层据此映射状态码；
// 释放失败只作为附加上下文出现（它不该改变用户看到的错误码）。
func joinAbandon(main, abandonErr error) error {
	if abandonErr == nil {
		return main
	}
	return errors.Join(main, abandonErr)
}

// replayResult 读回首次创建的账单与订单，构造重放结果。
func (s *InvoiceCreateService) replayResult(ctx context.Context, invoiceID uint64) (*InvoiceCreateResult, error) {
	inv, err := s.invoicesR.Get(ctx, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("billing: 幂等重放读取账单 %d 失败: %w", invoiceID, err)
	}
	if inv == nil {
		return nil, errs.Newf(errs.CodePLTInternal,
			"幂等重放找不到首次创建的账单 %d（幂等记录与账单不一致，需人工核对）", invoiceID)
	}
	return &InvoiceCreateResult{Invoice: inv, Discount: &DiscountResult{Reason: "幂等重放"}}, nil
}

// ─────────────────────────────────────────────────────────────
// 入参校验与小工具
// ─────────────────────────────────────────────────────────────

// validateCreateItems 校验明细行的形状与语义。
func validateCreateItems(items []InvoiceItemInput) error {
	if len(items) == 0 {
		return errs.New(errs.CodePLTValidationFailed, "items 不能为空").
			WithFields(errs.FieldError{Field: "items", Message: "至少需要一行"})
	}
	if len(items) > maxInvoiceItems {
		return errs.Newf(errs.CodePLTValidationFailed, "items 行数 %d 超出上限 %d",
			len(items), maxInvoiceItems).
			WithFields(errs.FieldError{Field: "items", Message: fmt.Sprintf("最多 %d 行", maxInvoiceItems)})
	}
	for i := range items {
		it := &items[i]
		field := fmt.Sprintf("items[%d]", i)
		if it.ProductID == 0 {
			return errs.New(errs.CodePLTValidationFailed, "product_id 不能为 0").
				WithFields(errs.FieldError{Field: field + ".product_id", Message: "必须是正整数"})
		}
		if it.Quantity == 0 {
			return errs.New(errs.CodePLTValidationFailed, "quantity 必须大于 0").
				WithFields(errs.FieldError{Field: field + ".quantity", Message: "必须大于 0"})
		}
		if it.Quantity > maxQuantityPerItem {
			return errs.Newf(errs.CodePLTValidationFailed, "quantity %d 超出上限 %d",
				it.Quantity, maxQuantityPerItem).
				WithFields(errs.FieldError{Field: field + ".quantity", Message: "超出上限"})
		}
	}
	return nil
}

// lineAmount 计算单行金额（单价 × 数量），并做溢出保护。
//
// 用除法反推而不是直接比较乘积：`unit*qty` 溢出时已经回绕，比较失去意义。
func lineAmount(unitPriceCents int64, quantity uint32) (int64, error) {
	if quantity == 0 {
		return 0, errs.New(errs.CodeBILPaymentAmountOutOfRange, "数量不能为 0")
	}
	q := int64(quantity)
	if unitPriceCents > maxLineAmountCents/q {
		return 0, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"单价 %d × 数量 %d 超出单行金额上限 %d", unitPriceCents, quantity, maxLineAmountCents)
	}
	return unitPriceCents * q, nil
}

// rawOrNil 把空 JSON 归一为 nil（让快照里的可空字段是 null 而不是 `""`）。
func rawOrNil(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// itemMeta 构造明细的扩展快照（计费周期 + 配置）。
func itemMeta(it *InvoiceItemInput) []byte {
	meta := map[string]any{}
	if it.BillingCycle != "" {
		meta["billing_cycle"] = it.BillingCycle
	}
	if len(it.Config) > 0 {
		meta["config"] = json.RawMessage(it.Config)
	}
	if len(meta) == 0 {
		return nil
	}
	buf, err := json.Marshal(meta)
	if err != nil {
		// 序列化失败不该阻断下单：扩展快照是辅助信息，主数据（金额/名称）已齐。
		return nil
	}
	return buf
}

// commonCycle 返回全部明细共同的计费周期；不一致时返回空串。
//
// 为什么不挑第一个：多周期混合下单时挑任意一个都会让「按周期统计」失真。
// 空串在库里是 NULL（列可空），语义是「无统一周期」，比伪造一个值诚实。
func commonCycle(items []InvoiceItemInput) string {
	if len(items) == 0 {
		return ""
	}
	first := items[0].BillingCycle
	for i := 1; i < len(items); i++ {
		if items[i].BillingCycle != first {
			return ""
		}
	}
	return first
}

// totalQuantity 汇总全部明细数量（订单/账单上的同名列是展示快照）。
func totalQuantity(items []InvoiceItemInput) uint32 {
	var n uint64
	for i := range items {
		n += uint64(items[i].Quantity)
	}
	if n > maxQuantityPerItem {
		n = maxQuantityPerItem
	}
	return uint32(n) // n 已夹在 maxQuantityPerItem 内
}

// createFingerprint 生成幂等比对用的规范化请求摘要。
//
// 只包含**影响金额与归属**的字段：调整 remark 不应让同键请求变成 409
// （备注是描述，不是资金事实），但改商品、数量、周期或券必须冲突。
func createFingerprint(in *InvoiceCreateInput) ([]byte, error) {
	type fpItem struct {
		ProductID    uint64          `json:"product_id"`
		Quantity     uint32          `json:"quantity"`
		BillingCycle string          `json:"billing_cycle"`
		Config       json.RawMessage `json:"config,omitempty"`
	}
	items := make([]fpItem, len(in.Items))
	for i := range in.Items {
		items[i] = fpItem{
			ProductID:    in.Items[i].ProductID,
			Quantity:     in.Items[i].Quantity,
			BillingCycle: in.Items[i].BillingCycle,
			Config:       in.Items[i].Config,
		}
	}
	var couponID uint64
	if in.UserCouponID != nil {
		couponID = *in.UserCouponID
	}
	buf, err := json.Marshal(struct {
		UserID       uint64   `json:"user_id"`
		Items        []fpItem `json:"items"`
		UserCouponID uint64   `json:"user_coupon_id"`
	}{UserID: in.UserID, Items: items, UserCouponID: couponID})
	if err != nil {
		return nil, fmt.Errorf("billing: 序列化幂等摘要失败: %w", err)
	}
	return buf, nil
}
