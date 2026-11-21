package services

// 续费报价（clientPreviewServiceRenewal）与续费下单（clientCreateServiceRenewal）。
//
// # 定价口径（这是本文件唯一值得细读的部分）
//
// 续费单价有两个来源，优先级**不可颠倒**：
//
//  1. `catalog_services.locked_pricing`（锁定定价）——服务开通时冻结的续费价。
//     用户当年按这个价买的，之后商品调价不应影响他。这是「锁定」二字的意思。
//  2. `catalog_products.pricing`（商品当前定价）——没有锁定定价时的兜底。
//
// 两者都是「周期 → 整数分」的映射；**不含任何折扣**。折扣按下面顺序叠加：
//
//	目录价 → 减会员等级折扣 → 减券（券以会员折后价为门槛基数）
//
// 顺序不能反：旧系统 `ServiceRenewService::previewForUser` 明确用
// 「会员折后价」作为券的门槛与计算基数（`$couponBase = max($amount - $memberDiscountAmount, 0)`）。
// 反过来会让「满 100 减 10」的券在会员价 95 时仍被判定可用。
//
// # 金额恒等式
//
//	payable_cents == amount_cents - member_discount_cents - discount_cents
//
// 且 payable >= 1（0 元账单没有支付入口，会永久卡住——见 billing.CalculateDiscount）。
//
// # 为什么不 import catalog / billing
//
// 单价读 `ProductPricingReader`，会员折扣读 `MemberDiscounter`，券读
// `CouponReader` + `CouponDiscounter`，下单读 `OrderPlacer`。
// 全部由 `cmd/adapter` 实现，本文件只做**算术与顺序**。
//
// # 一次性商品
//
// `onetime` 没有续费概念：报价返回 409 而不是「0 元」，下单同样拒绝。
// 让用户对一笔不存在的东西看到价格，比拒绝更糟。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 计费周期与月数（续费扩展到期时间的唯一依据）。
//
// 与 catalog 的 BillingCycle 同值；本包不 import 它，因此这里保留一份。
// **两份必须一致**：月数算错会直接把到期时间推到错误的日子，属于账务事故。
var renewalCycleMonths = map[string]int{
	"monthly":      1,
	"quarterly":    3,
	"semiannually": 6,
	"annually":     12,
	"biennially":   24,
	"triennially":  36,
}

// 周期在报价里的排序（与旧系统 `CYCLE_SORT_MAP` 一致：短周期在前）。
var renewalCycleOrder = []string{
	"monthly", "quarterly", "semiannually", "annually", "biennially", "triennially",
}

// RenewalOption 是一个可选续费周期的报价。
type RenewalOption struct {
	BillingCycle        string
	ListPriceCents      int64
	MemberDiscountCents int64
	DiscountCents       int64
	AmountCents         int64
}

// RenewalQuote 是续费报价。
type RenewalQuote struct {
	// QuoteID 是本次报价的标识。
	//
	// 当前实现**不持久化**：续费下单不校验 quote_id（它只是给前端做
	// 「我看到的价就是下单的价」的展示锚点）。见 coordinatorTodo：
	// 若要支持「锁价下单」，需要新增报价存储表（catalog_service_quotes）。
	QuoteID string
	// ServiceID / UserID 供调用方与前端对齐。
	ServiceID uint64
	// BillingCycle 是**本次选中**的周期（入参为空时取服务自身周期）。
	BillingCycle        string
	ListPriceCents      int64
	MemberDiscountCents int64
	DiscountCents       int64
	AmountCents         int64
	Currency            string
	ExpiresAt           time.Time
	CurrentExpiresAt    *time.Time
	NewExpiresAt        *time.Time
	// Options 是全部可选周期的报价（含本次选中的那个）。
	Options []RenewalOption
}

// quoteTTL 是报价有效期。
//
// 15 分钟：足够用户看完再下单，又短到商品改价后不会长期拿着旧价。
// 当前不做锁价（下单时重算），这个字段只用于前端展示倒计时。
const quoteTTL = 15 * time.Minute

// RenewalUseCase 是续费报价与下单用例。
type RenewalUseCase struct {
	services  ServiceRepository
	pricing   ProductPricingReader
	members   MemberDiscounter // 可为 nil（无会员折扣）
	coupons   CouponReader     // 可为 nil（不支持选券）
	discounts CouponDiscounter // 可为 nil（与 coupons 同生共死）
	first     FirstOrderChecker
	placer    OrderPlacer
	clock     Clock
	quoteSeq  func() string
}

// RenewalDeps 是续费用例的依赖集合。
//
// 用结构体而不是长参数列表：依赖已达 8 个，位置参数必然传错。
type RenewalDeps struct {
	Services  ServiceRepository
	Pricing   ProductPricingReader
	Members   MemberDiscounter
	Coupons   CouponReader
	Discounts CouponDiscounter
	First     FirstOrderChecker
	Placer    OrderPlacer
	Clock     Clock
	// QuoteSeq 生成报价 ID（缺省用时间戳 + 自增序号）。
	QuoteSeq func() string
}

// NewRenewalUseCase 构造。
//
// **必填**：Services / Pricing / First / Placer。
// 会员折扣与券是**可选能力**，但必须成对注入：只有 Coupons 没有 Discounts
// 会让「券能用但算不出减免」，那种装配错误应在启动时暴露。
func NewRenewalUseCase(deps *RenewalDeps) (*RenewalUseCase, error) {
	if deps == nil {
		return nil, errs.New(errs.CodePLTInternal, "services: RenewalDeps 不能为 nil")
	}
	switch {
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: RenewalDeps.Services 不能为 nil")
	case deps.Pricing == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: RenewalDeps.Pricing 不能为 nil（续费必须能读到定价）")
	case deps.First == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: RenewalDeps.First 不能为 nil（首单券判定缺失）")
	case deps.Placer == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: RenewalDeps.Placer 不能为 nil（续费下单必须能落单）")
	case (deps.Coupons == nil) != (deps.Discounts == nil):
		return nil, errs.New(errs.CodePLTInternal,
			"services: Coupons 与 Discounts 必须同时注入或同时为 nil（只注入一个会让券算不出减免）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	seq := deps.QuoteSeq
	if seq == nil {
		var n uint64
		seq = func() string {
			n++
			return fmt.Sprintf("q_%d_%d", clock().UTC().UnixNano(), n)
		}
	}
	return &RenewalUseCase{
		services:  deps.Services,
		pricing:   deps.Pricing,
		members:   deps.Members,
		coupons:   deps.Coupons,
		discounts: deps.Discounts,
		first:     deps.First,
		placer:    deps.Placer,
		clock:     clock,
		quoteSeq:  seq,
	}, nil
}

// PreviewInput 是续费报价入参。
type PreviewInput struct {
	ServiceID uint64
	UserID    uint64
	// BillingCycle 为空时取服务自身周期。
	BillingCycle string
	// UserCouponID 可选；不传则只报会员折扣。
	UserCouponID *uint64
}

// Preview 计算续费报价。
func (u *RenewalUseCase) Preview(ctx context.Context, in *PreviewInput) (*RenewalQuote, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "报价入参不能为 nil")
	}
	svc, err := loadOwn(ctx, u.services, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	if rerr := ensureRenewable(svc); rerr != nil {
		return nil, rerr
	}

	prices, err := u.unitPrices(ctx, svc)
	if err != nil {
		return nil, err
	}

	selected := strings.TrimSpace(in.BillingCycle)
	if selected == "" {
		selected = svc.BillingCycle
	}
	if _, ok := renewalCycleMonths[selected]; !ok {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"billing_cycle 非法：%q（只允许 %s）",
			in.BillingCycle, strings.Join(renewalCycleOrder, " / ")).
			WithFields(errs.FieldError{
				Field:   "billing_cycle",
				Message: "只允许 " + strings.Join(renewalCycleOrder, " / "),
			})
	}

	coupon, err := u.loadCoupon(ctx, in.UserID, in.UserCouponID)
	if err != nil {
		return nil, err
	}
	firstOrder, err := u.first.IsFirstOrder(ctx, in.UserID)
	if err != nil {
		return nil, fmt.Errorf("services: 判定首单资格失败: %w", err)
	}

	options := make([]RenewalOption, 0, len(renewalCycleOrder))
	var chosen *RenewalOption
	for _, cycle := range renewalCycleOrder {
		unit, ok := prices[cycle]
		if !ok || unit <= 0 {
			// 该周期没有定价（商品只卖月付）：跳过而不是报「0 元」。
			continue
		}
		opt, oerr := u.priceCycle(ctx, svc, cycle, unit, coupon, firstOrder)
		if oerr != nil {
			return nil, oerr
		}
		options = append(options, *opt)
		if cycle == selected {
			chosen = opt
		}
	}
	if chosen == nil {
		// 选中的周期没有定价：明确说「这个周期不可续费」，不要退回默认周期
		// ——那会让用户以为他选的是年付，实际拿到月付账单。
		return nil, errStateConflict(fmt.Sprintf("服务不支持按 %s 周期续费", selected))
	}

	now := u.clock().UTC()
	var newExpires *time.Time
	if svc.ExpiresAt != nil {
		t := addMonths(*svc.ExpiresAt, renewalCycleMonths[selected])
		newExpires = &t
	} else {
		// 永久有效（expires_at IS NULL）：续费没有起点，不推算新到期时间。
		newExpires = nil
	}

	return &RenewalQuote{
		QuoteID:             u.quoteSeq(),
		ServiceID:           svc.ID,
		BillingCycle:        selected,
		ListPriceCents:      chosen.ListPriceCents,
		MemberDiscountCents: chosen.MemberDiscountCents,
		DiscountCents:       chosen.DiscountCents,
		AmountCents:         chosen.AmountCents,
		Currency:            currencyCNY,
		ExpiresAt:           now.Add(quoteTTL),
		CurrentExpiresAt:    svc.ExpiresAt,
		NewExpiresAt:        newExpires,
		Options:             options,
	}, nil
}

// currencyCNY 是唯一支持的币种。
const currencyCNY = "CNY"

// priceCycle 计算单个周期的报价。
func (u *RenewalUseCase) priceCycle(
	ctx context.Context, svc *Service, cycle string, unitCents int64,
	coupon *Coupon, firstOrder bool,
) (*RenewalOption, error) {
	memberDiscount := int64(0)
	if u.members != nil {
		d, err := u.members.MemberDiscount(ctx, svc.UserID, svc.ProductID, unitCents)
		if err != nil {
			return nil, fmt.Errorf("services: 计算会员折扣失败: %w", err)
		}
		memberDiscount = clampDiscount(d, unitCents)
	}

	// 券以会员折后价为基数（旧系统同口径）。
	couponBase := unitCents - memberDiscount
	couponDiscount := int64(0)
	if coupon != nil && u.discounts != nil {
		d, err := u.discounts.Discount(coupon, couponBase, firstOrder)
		if err != nil {
			return nil, fmt.Errorf("services: 计算券减免失败: %w", err)
		}
		couponDiscount = clampDiscount(d, couponBase)
	}

	payable := couponBase - couponDiscount
	if payable < 0 {
		payable = 0
	}
	return &RenewalOption{
		BillingCycle:        cycle,
		ListPriceCents:      unitCents,
		MemberDiscountCents: memberDiscount,
		DiscountCents:       couponDiscount,
		AmountCents:         payable,
	}, nil
}

// clampDiscount 把减免夹到 [0, amount]。
//
// 实现方（billing.CalculateDiscount）已经保证过这件事，这里再兜一次：
// 减免超过金额会产出负应付，写进账单后与 `ck_invoice_amounts` 冲突，
// 报出来的是一条看不懂的约束错误。
func clampDiscount(d, amount int64) int64 {
	if d <= 0 || amount <= 0 {
		return 0
	}
	if d > amount {
		return amount
	}
	return d
}

// loadCoupon 解析可选的 user_coupon_id。
func (u *RenewalUseCase) loadCoupon(ctx context.Context, userID uint64, userCouponID *uint64) (*Coupon, error) {
	if userCouponID == nil {
		return nil, nil
	}
	if *userCouponID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "user_coupon_id 不能为 0").
			WithFields(errs.FieldError{Field: "user_coupon_id", Message: "必须是正整数"})
	}
	if u.coupons == nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"当前部署不支持使用优惠券").WithFields(
			errs.FieldError{Field: "user_coupon_id", Message: "不支持"})
	}
	c, ok, err := u.coupons.ReadUsableCoupon(ctx, userID, *userCouponID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取优惠券失败: %w", err)
	}
	if !ok || c == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "优惠券不可用或不属于当前用户").
			WithFields(errs.FieldError{Field: "user_coupon_id", Message: "不可用"})
	}
	return c, nil
}

// unitPrices 读出「周期 → 单价（分）」。
//
// 优先级见文件头：锁定定价优先，其次商品定价。
//
// **只认整数分的键名**：`locked_pricing` 在新系统里的形状是
// `{"monthly":{"enabled":true,"base_amount_cents":9900,...}}`；
// 旧系统的 `base_amount` / `manual_amount` 是**元**（带小数），
// 本函数**不读**那两个键——把 99.00 当 99 分会少收 98.01 元。
func (u *RenewalUseCase) unitPrices(ctx context.Context, svc *Service) (map[string]int64, error) {
	if len(svc.LockedPricing) > 0 {
		prices, err := decodeLockedPricing(svc.LockedPricing)
		if err != nil {
			return nil, errs.Newf(errs.CodePLTInternal,
				"服务 %d 的锁定定价无法解析: %v", svc.ID, err)
		}
		if len(prices) > 0 {
			return prices, nil
		}
	}

	if svc.ProductID == 0 {
		return nil, errs.Newf(errs.CodePLTInternal, "服务 %d 缺少商品 ID，无法定价", svc.ID)
	}
	product, err := u.pricing.ReadPricing(ctx, svc.ProductID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取商品定价失败: %w", err)
	}
	if product == nil {
		return nil, errs.Newf(errs.CodePLTInternal, "服务 %d 关联的商品 %d 不存在", svc.ID, svc.ProductID)
	}
	return product.PricingCents, nil
}

// lockedPricingCycle 是锁定定价里一个周期的**新系统**形状。
//
// `BaseAmountCents` / `ManualAmountCents` 是整数分；
// `ManualAmountCents` 优先（运营手工调整过的价），其次是基础快照价。
type lockedPricingCycle struct {
	Enabled           *bool  `json:"enabled"`
	BaseAmountCents   *int64 `json:"base_amount_cents"`
	ManualAmountCents *int64 `json:"manual_amount_cents"`
}

// decodeLockedPricing 解码锁定定价。
//
// 三种形态都要能解：
//  1. 新结构：`{"monthly":{"enabled":true,"base_amount_cents":9900,...}}`
//  2. 旧结构：`{"monthly":9900}`（纯整数分映射）
//  3. 空 / `{}`：返回空 map，调用方回落到商品定价
//
// 显式 `"enabled": false` 的周期**不返回**：那表示「该周期不可续费」，
// 返回价格会让用户看到可点的选项。
func decodeLockedPricing(raw []byte) (map[string]int64, error) {
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(generic))
	for cycle, val := range generic {
		if _, known := renewalCycleMonths[cycle]; !known {
			continue
		}
		var plain int64
		if err := json.Unmarshal(val, &plain); err == nil {
			if plain > 0 {
				out[cycle] = plain
			}
			continue
		}
		var structured lockedPricingCycle
		if err := json.Unmarshal(val, &structured); err != nil {
			// 形态不认识：**跳过该周期**而不是整体失败。
			// 一个周期的锁价坏了不该让整台服务无法续费。
			continue
		}
		if structured.Enabled != nil && !*structured.Enabled {
			continue
		}
		amount := int64(0)
		if structured.ManualAmountCents != nil && *structured.ManualAmountCents > 0 {
			amount = *structured.ManualAmountCents
		} else if structured.BaseAmountCents != nil {
			amount = *structured.BaseAmountCents
		}
		if amount > 0 {
			out[cycle] = amount
		}
	}
	return out, nil
}

// ensureRenewable 校验服务状态是否允许续费。
//
// 终止态不可续费（终态凭据，续费等于复活）；开通中不可续费（还没交付完）；
// 异常态**允许**续费——那是运营引导用户「续费即可恢复」的常见路径。
func ensureRenewable(svc *Service) error {
	switch svc.Status {
	case StatusTerminated:
		return errStateConflict("服务已终止，不能续费")
	case StatusProvisioning:
		return errStateConflict("服务正在开通中，暂不能续费")
	case StatusActive, StatusSuspended, StatusFailed:
		// 允许：暂停/异常态引导用户「续费即可恢复」是常见路径。
	case "":
		// 空状态由 Validate 拦下，走不到这里；显式列出以免 exhaustive 报警。
		return errs.New(errs.CodePLTInternal, "services: 服务状态为空（数据异常）")
	}
	if svc.BillingCycle == cycleOnetime {
		return errStateConflict("一次性计费的服务不支持续费")
	}
	return nil
}

// CreateInput 是续费下单入参。
type CreateInput struct {
	ServiceID      uint64
	UserID         uint64
	BillingCycle   string
	UserCouponID   *uint64
	IdempotencyKey string
}

// Create 创建续费订单与账单。
//
// 金额**重新计算**而不是信前端的 quote_id：报价与下单之间商品可能已改价，
// 以报价为准等于给了一个「持有旧价」的后门。签发的 quote_id 本就只作展示。
func (u *RenewalUseCase) Create(ctx context.Context, in *CreateInput) (*RenewalOrder, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "下单入参不能为 nil")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"缺少 Idempotency-Key（续费是资金类写操作）")
	}

	quote, err := u.Preview(ctx, &PreviewInput{
		ServiceID:    in.ServiceID,
		UserID:       in.UserID,
		BillingCycle: in.BillingCycle,
		UserCouponID: in.UserCouponID,
	})
	if err != nil {
		return nil, err
	}
	if quote.AmountCents <= 0 {
		// 报价为 0 说明该周期单价为 0（免费周期）。免费续费可以走，但没有任何
		// 支付入口能推进一张 0 元账单，因此明确拒绝并让运营改价。
		return nil, errStateConflict("续费应付金额为 0，无法生成账单（该周期定价为 0）")
	}

	svc, err := loadOwn(ctx, u.services, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	product, err := u.pricing.ReadPricing(ctx, svc.ProductID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取商品定价失败: %w", err)
	}
	if product == nil {
		return nil, errs.Newf(errs.CodePLTInternal,
			"服务 %d 关联的商品 %d 不存在", svc.ID, svc.ProductID)
	}
	if len(product.Snapshot) == 0 {
		return nil, errs.Newf(errs.CodePLTInternal,
			"商品 %d 缺少快照，无法在下单时冻结价格", svc.ProductID)
	}

	var couponCode *string
	if in.UserCouponID != nil {
		c, cerr := u.loadCoupon(ctx, in.UserID, in.UserCouponID)
		if cerr != nil {
			return nil, cerr
		}
		if c != nil && strings.TrimSpace(c.Code) != "" {
			code := c.Code
			couponCode = &code
		}
	}

	order, err := u.placer.Place(ctx, &PlaceOrderInput{
		UserID:              in.UserID,
		ProductID:           svc.ProductID,
		ServiceID:           svc.ID,
		Type:                "renew",
		BillingCycle:        quote.BillingCycle,
		Quantity:            1,
		AmountCents:         quote.ListPriceCents,
		MemberDiscountCents: quote.MemberDiscountCents,
		DiscountCents:       quote.DiscountCents,
		CouponCode:          couponCode,
		UserCouponID:        in.UserCouponID,
		ProductSnapshot:     product.Snapshot,
		IdempotencyKey:      in.IdempotencyKey,
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

// addMonths 在给定时刻上增加月份。
//
// 用 `AddDate` 而不是 `Add(30*24h)`：账期是**日历月**，30 天累加会让
// 「1 月 31 日买的月付服务」在 12 个月后错位半个月。
// Go 的 AddDate 对月末有归一行为（1/31 + 1 月 = 3/2 或 3/3），
// 与旧系统 `Carbon::addMonth()` 一致，故不再另做夹取。
func addMonths(from time.Time, months int) time.Time {
	return from.AddDate(0, months, 0)
}
