package services

// 订单计价：目录价 → 会员折扣 → 券。
//
// # 为什么单独一个文件（单源要求）
//
// 续费（renewal.go）、流量包（traffic.go）、升降配（upgrade.go）三个下单路径
// 必须**逐字**共用同一套计算顺序，否则会出现「同一个用户、同一笔目录价，
// 续费算 95 元、流量包算 100 元」这种无法向用户解释的差异——而差异的来源
// 只是某个文件里少调了一次会员折扣。
//
// 旧系统三处各自实现（`ServiceRenewService::previewForUser`、
// `ServiceTrafficPackageService::quoteForService`、
// `ServiceUpgradeService::quoteForUser`），其中流量包与升降配根本不叠加会员
// 折扣与券。新系统统一到本文件：**先减会员折扣，再以折后价为门槛与基数算券**，
// 顺序不可颠倒（旧系统 `ServiceRenewService` 的券门槛口径：
// `$couponBase = max($amount - $memberDiscountAmount, 0)`）。
//
// # 金额恒等式
//
//	ListPriceCents - MemberDiscountCents - DiscountCents == AmountCents
//	且 AmountCents >= 0（下单时再由 OrderPlacer 要求 >= 1）
//
// 减免一律夹到 [0, 基数]：减免超过金额会产出负应付，写进账单后与
// `ck_invoice_amounts` 冲突，报出来的是一条看不懂的约束错误。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// DiscountedAmount 是一次「目录价 → 应付」的计算结果。
//
// **不含币种**：本域只支持 CNY（`currencyCNY`），币种由各用例输出时补齐。
type DiscountedAmount struct {
	// ListPriceCents 是目录价（未扣任何优惠）。
	ListPriceCents int64
	// MemberDiscountCents 是会员等级减免（分），恒 >= 0。
	MemberDiscountCents int64
	// DiscountCents 是券减免（分），恒 >= 0。
	DiscountCents int64
	// AmountCents 是应付（分）= 目录价 - 两项减免，恒 >= 0。
	AmountCents int64
	// CouponCode 是被使用的券码（落账单快照用）；未用券为 nil。
	CouponCode *string
}

// quoteContext 是一次报价中「与具体周期/档位无关」的优惠上下文。
//
// 单独成结构而不是每次现查：一次续费报价会对 6 个周期各算一次价，
// 逐周期重查「首单资格」与「券可用性」会让一次预览打 12 次库，
// 且两次查询之间券状态可能变化，同一张报价里出现不一致的结果。
type quoteContext struct {
	// coupon 为 nil 表示本次不使用券。
	coupon *Coupon
	// firstOrder 是首单资格（首单券的判定依据）。
	firstOrder bool
}

// discounters 是会员折扣与券的计算器。
//
// 三项能力都是**可选**：未接线的部署按「无折扣」处理（与 renewal.go 的
// 既有语义一致）。券读取与券计算必须成对注入——只有一半时带
// `user_coupon_id` 的请求一律 422，绝不落一张「记了券但没减钱」的账单。
type discounters struct {
	members   MemberDiscounter
	coupons   CouponReader
	discounts CouponDiscounter
	first     FirstOrderChecker
}

// newDiscounters 构造。
//
// 与 `NewRenewalUseCase` 的检查口径一致：Coupons 与 Discounts 必须同生共死。
// 这里不返回错误（构造期由各 UseCase 的构造函数统一校验），而是把不一致的
// 装配降级成「不支持用券」——`loadQuoteContext` 会在用户真的传券时 422。
func newDiscounters(members MemberDiscounter, coupons CouponReader,
	discounts CouponDiscounter, first FirstOrderChecker) *discounters {
	if (coupons == nil) != (discounts == nil) {
		coupons, discounts = nil, nil
	}
	if first == nil {
		// 没有首单判定时按「不是首单」处理：首单券不会被误放行
		// （宁可少减一次，也不能让一张限首单的券被老客户用掉）。
		first = alwaysNotFirstOrder{}
	}
	return &discounters{members: members, coupons: coupons, discounts: discounts, first: first}
}

// alwaysNotFirstOrder 是 FirstOrderChecker 的兜底实现。
type alwaysNotFirstOrder struct{}

// IsFirstOrder 恒返回 false。
func (alwaysNotFirstOrder) IsFirstOrder(context.Context, uint64) (bool, error) {
	return false, nil
}

// loadQuoteContext 读取本次报价的优惠上下文。
//
// `userCouponID` 非 nil 但部署未接券能力时返回 422（不是静默忽略：
// 用户会以为券已经用上了，而账单里没有这笔减免）。
func (d *discounters) loadQuoteContext(
	ctx context.Context, userID uint64, userCouponID *uint64,
) (*quoteContext, error) {
	qc := &quoteContext{}
	coupon, err := loadUsableCoupon(ctx, d.coupons, userID, userCouponID)
	if err != nil {
		return nil, err
	}
	qc.coupon = coupon
	first, err := d.first.IsFirstOrder(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("services: 判定首单资格失败: %w", err)
	}
	qc.firstOrder = first
	return qc, nil
}

// price 计算一笔目录价的应付。
func (d *discounters) price(
	ctx context.Context, userID, productID uint64, listPriceCents int64, qc *quoteContext,
) (*DiscountedAmount, error) {
	if listPriceCents < 0 {
		return nil, errs.Newf(errs.CodePLTInternal,
			"services: 目录价不能为负（%d 分）", listPriceCents)
	}
	memberDiscount := int64(0)
	if d.members != nil && listPriceCents > 0 {
		v, err := d.members.MemberDiscount(ctx, userID, productID, listPriceCents)
		if err != nil {
			return nil, fmt.Errorf("services: 计算会员折扣失败: %w", err)
		}
		memberDiscount = clampDiscount(v, listPriceCents)
	}

	// 券以**会员折后价**为基数与门槛（顺序不可颠倒）。
	couponBase := listPriceCents - memberDiscount
	couponDiscount := int64(0)
	var couponCode *string
	if qc != nil && qc.coupon != nil && d.discounts != nil {
		v, err := d.discounts.Discount(qc.coupon, couponBase, qc.firstOrder)
		if err != nil {
			return nil, fmt.Errorf("services: 计算券减免失败: %w", err)
		}
		couponDiscount = clampDiscount(v, couponBase)
		if code := strings.TrimSpace(qc.coupon.Code); code != "" {
			couponCode = &code
		}
	}

	payable := couponBase - couponDiscount
	if payable < 0 {
		payable = 0
	}
	return &DiscountedAmount{
		ListPriceCents:      listPriceCents,
		MemberDiscountCents: memberDiscount,
		DiscountCents:       couponDiscount,
		AmountCents:         payable,
		CouponCode:          couponCode,
	}, nil
}

// loadUsableCoupon 解析可选的 user_coupon_id。
//
// 抽成包级函数供续费/流量包/升降配共用：券的「可用」判定有 6 条
// （持券状态/占用/模板启用/软删/未生效/已过期），三处各写一份必然漂移，
// 而漂移的后果是「预览说能用、下单说不能用」。
func loadUsableCoupon(
	ctx context.Context, reader CouponReader, userID uint64, userCouponID *uint64,
) (*Coupon, error) {
	if userCouponID == nil {
		return nil, nil
	}
	if *userCouponID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "user_coupon_id 不能为 0").
			WithFields(errs.FieldError{Field: "user_coupon_id", Message: "必须是正整数"})
	}
	if reader == nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"当前部署不支持使用优惠券").WithFields(
			errs.FieldError{Field: "user_coupon_id", Message: "不支持"})
	}
	c, ok, err := reader.ReadUsableCoupon(ctx, userID, *userCouponID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取优惠券失败: %w", err)
	}
	if !ok || c == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "优惠券不可用或不属于当前用户").
			WithFields(errs.FieldError{Field: "user_coupon_id", Message: "不可用"})
	}
	return c, nil
}

// defaultQuoteSeq 生成默认的报价 ID 生成器（时间戳 + 进程内自增）。
//
// 报价 ID 只是「我看到的价就是下单的价」的展示锚点，**不参与下单校验**：
// 三种下单路径都在提交时重算，以实时价为准（见各自的 Create 注释）。
func defaultQuoteSeq(clock Clock) func() string {
	var n uint64
	return func() string {
		n++
		return fmt.Sprintf("q_%d_%d", clock().UTC().UnixNano(), n)
	}
}

// quoteTTLDefault 是报价有效期。
//
// 15 分钟：足够用户看完再下单，又短到商品改价后不会长期拿着旧价。
// 当前不做锁价（下单时重算），这个字段只用于前端展示倒计时。
const quoteTTLDefault = 15 * time.Minute

// PlacedOrder 是「已落单」的对外视图（账单为资金真源）。
//
// 类型别名而不是新结构：续费、流量包、升降配三种下单产出的账单形状完全
// 相同（billing 域 `Invoice` 的同一份投影），HTTP 层因此可以共用
// `newInvoiceDTO`。起一个中性名字，避免流量包代码里出现 `RenewalOrder`
// 这种会误导读者以为「只有续费才产出它」的类型名。
type PlacedOrder = RenewalOrder
