package adapter

// 下单相关的跨域桥接：商品定价、优惠券解析、首单判定。
//
// # 为什么需要这一层
//
// billing 域不得 import catalog（域隔离硬规则），而「按 product_id 定价」
// 只有 catalog 能回答。`billing.ProductPricer` / `billing.CouponResolver` /
// `billing.FirstOrderChecker` 都是消费方定义的接口，本文件按结构满足它们。
//
// # 定价读的是哪个价
//
// 直接读 `catalog_products.pricing`（每周期单价）而不是走
// `catalog.CalculatePrice`：后者处理的是「周期折扣 + 数量阶梯 + 属性附加」，
// 那些规则**当前没有落库来源**（`catalog_products.pricing` 只有
// `{cycle: cents}` 一档），把它接进来等于让下单依赖一组并不存在的配置。
// 本实现口径：
//
//	单价 = pricing[cycle]（分），数量乘在 billing 侧
//	初装费暂不计入（无独立账单行，见 coordinatorTodo）
//
// 商品不存在 / 已软删 / 未上架 / 周期未定价 一律业务错误——
// 不返回 0 价：0 元账单无法走任何支付入口，且会绕过「至少 1 分」的下单校验。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/catalog"
	"caiwu/reconstruction/internal/platform/errs"
)

// CatalogPricerRepo 实现 `billing.ProductPricer`。
//
// 读 catalog 的商品行（经 sqlc 生成的 `GetProductByID`，已带
// `deleted_at IS NULL`），并把 pricing JSON 按周期取单价。
type CatalogPricerRepo struct {
	q *dbgen.Queries
}

// NewCatalogPricerRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewCatalogPricerRepo(db *sql.DB) (*CatalogPricerRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogPricerRepo{q: dbgen.New(db)}, nil
}

var _ billing.ProductPricer = (*CatalogPricerRepo)(nil)

// Price 返回该商品在该周期下的单价与下单快照。
//
// 空 cycle 时按 `monthly` 处理：契约里 `billing_cycle` 是可选字段，
// 而商品必有月付价（新系统所有售卖商品的定价表都含 monthly）。
// 若某商品确实没有月付价，下面的「未定价」分支会明确拒绝，而不是猜一个周期。
func (r *CatalogPricerRepo) Price(ctx context.Context, productID uint64, cycle string, quantity uint32) (*billing.PricedProduct, error) {
	if r == nil || r.q == nil {
		return nil, errors.New("adapter: 商品定价仓储未初始化")
	}
	if productID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "product_id 不能为 0")
	}
	row, err := r.q.GetProductByID(ctx, productID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 与 catalog 域同一错误码：客户端据此可知「这个商品不存在/已下架」。
			return nil, errs.Newf(errs.CodeCATProductNotFound, "商品 %d 不存在或已删除", productID)
		}
		return nil, fmt.Errorf("adapter: 查询商品 %d 失败: %w", productID, err)
	}

	pricing, err := parsePricingCents(row.Pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价配置无法解析: %w", productID, err)
	}

	effCycle := cycle
	if effCycle == "" {
		effCycle = string(catalog.CycleMonthly)
	}
	if !catalog.BillingCycle(effCycle).Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"计费周期 %q 不在允许范围内（monthly/quarterly/semiannually/annually/biennially/triennially/onetime）",
			effCycle)
	}
	unit, ok := pricing[effCycle]
	if !ok {
		return nil, errs.Newf(errs.CodeCATPriceInvalid,
			"商品 %d 未配置周期 %s 的价格", productID, effCycle)
	}
	if unit <= 0 {
		// 0 元单价会让整单应付变成 0，而 0 元账单无法支付（BIL-DISC-2）。
		return nil, errs.Newf(errs.CodeCATPriceInvalid,
			"商品 %d 的周期 %s 单价为 %d 分（必须大于 0）", productID, effCycle, unit)
	}

	// 售卖闸门：软删已由 SQL 过滤，这里判上架与库存。
	if st, serr := catalog.ProductStatusFromDB(row.Status); serr != nil {
		return nil, serr
	} else if !st.Sellable() {
		return nil, errs.Newf(errs.CodeCATProductOffSale, "商品 %d 已下架，不可下单", productID)
	}
	if row.Stock == 0 {
		return nil, errs.Newf(errs.CodeCATProductOffSale, "商品 %d 库存不足，不可下单", productID)
	}

	snapshot, err := buildProductSnapshot(productID, effCycle, unit, quantity, &row)
	if err != nil {
		return nil, err
	}

	name := row.Name
	if row.CustomDisplayName.Valid && row.CustomDisplayName.String != "" {
		name = row.CustomDisplayName.String
	}
	return &billing.PricedProduct{Name: name, UnitPriceCents: unit, Snapshot: snapshot}, nil
}

// parsePricingCents 解析 `catalog_products.pricing`。
//
// 期望形状：`{"monthly": 9900, "annually": 99000}`。
// 未知周期与负价**报错而非跳过**：定价配置写错时，跳过会让某个周期
// 看起来「没有价格」，事后排查无从知道是配置错还是确实不卖该周期。
func parsePricingCents(raw json.RawMessage) (map[string]int64, error) {
	if len(raw) == 0 {
		return map[string]int64{}, nil
	}
	var pricing map[string]int64
	if err := json.Unmarshal(raw, &pricing); err != nil {
		return nil, fmt.Errorf("pricing 不是 {周期: 整数分} 形状: %w", err)
	}
	for cycle, cents := range pricing {
		if !catalog.BillingCycle(cycle).Valid() {
			return nil, fmt.Errorf("出现未知计费周期 %q", cycle)
		}
		if cents < 0 {
			return nil, fmt.Errorf("周期 %s 的价格为负：%d 分", cycle, cents)
		}
	}
	return pricing, nil
}

// buildProductSnapshot 冻结下单时的商品快照。
//
// **必须包含定价与配置**：商品改价后历史订单要能还原「当时多少钱、买了什么」。
// 只写 `{"id": ...}` 等于没有快照（BIL-ORDER-1 的教训）。
func buildProductSnapshot(
	productID uint64,
	cycle string,
	unitPriceCents int64,
	quantity uint32,
	row *dbgen.GetProductByIDRow,
) ([]byte, error) {
	payload := map[string]any{
		"product_id":       productID,
		"name":             row.Name,
		"product_type":     row.ProductType,
		"console_template": row.ConsoleTemplate,
		"billing_cycle":    cycle,
		"unit_price_cents": unitPriceCents,
		"quantity":         quantity,
		"pricing_cents":    json.RawMessage(row.Pricing),
		"captured_at":      time.Now().UTC().Format(time.RFC3339),
	}
	if row.CustomDisplayName.Valid {
		payload["custom_display_name"] = row.CustomDisplayName.String
	}
	if row.ServiceTypeCode.Valid {
		payload["service_type_code"] = row.ServiceTypeCode.String
	}
	if row.ConfigOptions != nil {
		payload["config_options"] = json.RawMessage(*row.ConfigOptions)
	}
	if row.PurchaseRequires != nil {
		payload["purchase_requires"] = json.RawMessage(*row.PurchaseRequires)
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化商品 %d 下单快照失败: %w", productID, err)
	}
	return buf, nil
}

// ─────────────────────────────────────────────────────────────
// 优惠券
// ─────────────────────────────────────────────────────────────

// BillingCouponResolver 实现 `billing.CouponResolver` 与 `billing.FirstOrderChecker`。
//
// 直读 `billing_user_coupons` / `billing_coupons` / `billing_orders`。
// 两张券表都属于 billing 域，但本适配器仍然手写 SQL（与 billing.go 同口径：
// 需要的列集与生成查询不一致）。
type BillingCouponResolver struct {
	db *sql.DB
	// now 可在测试中替换（券有效期判定）。
	now func() time.Time
}

// NewBillingCouponResolver 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingCouponResolver(db *sql.DB) (*BillingCouponResolver, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingCouponResolver{db: db, now: time.Now}, nil
}

var (
	_ billing.CouponResolver    = (*BillingCouponResolver)(nil)
	_ billing.FirstOrderChecker = (*BillingCouponResolver)(nil)
)

// Resolve 按用户持券 ID 取券模板的计算字段。
//
// 校验顺序（每一步失败都返回 422，不降级成「不用券」）：
//  1. 持券记录存在且属于该用户；
//  2. 状态为「持有」（1）——已使用/已回收不可再用；
//  3. 占用未过期（`reserved_until` 为 NULL 或已过期）；
//  4. 模板启用、未软删、在有效期内。
func (r *BillingCouponResolver) Resolve(ctx context.Context, userCouponID, userID uint64) (*billing.CouponResolution, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: 优惠券仓储未初始化")
	}
	if userCouponID == 0 {
		return nil, couponInvalid("user_coupon_id 不能为 0")
	}

	var (
		status        int
		reservedUntil sql.NullTime
		couponID      uint64
		couponStatus  int
		couponDeleted sql.NullTime
		startsAt      sql.NullTime
		expiresAt     sql.NullTime

		name               string
		code               string
		discountType       string
		discountValueCents int64
		discountPercentBp  sql.NullInt32
		minAmountCents     int64
		maxDiscountCents   sql.NullInt64
		firstOrderOnly     bool
	)
	err := billingConn(ctx, r.db).QueryRowContext(ctx, getCouponForOrderSQL, userCouponID, userID).Scan(
		&status, &reservedUntil, &couponID,
		&name, &code, &discountType, &discountValueCents, &discountPercentBp,
		&minAmountCents, &maxDiscountCents, &firstOrderOnly,
		&couponStatus, &couponDeleted, &startsAt, &expiresAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, couponInvalid("优惠券不存在或不属于当前用户")
		}
		return nil, fmt.Errorf("adapter: 查询持券 %d 失败: %w", userCouponID, err)
	}

	// status: 1=持有 2=已使用 3=已回收（迁移注释）。
	if status != 1 {
		return nil, couponInvalid(fmt.Sprintf("优惠券当前状态（%d）不可用（1=持有 2=已使用 3=已回收）", status))
	}
	now := r.now()
	if reservedUntil.Valid && reservedUntil.Time.After(now) {
		return nil, couponInvalid("优惠券已被另一笔未支付订单占用，请完成或取消该订单后再试")
	}
	if couponStatus != 1 {
		return nil, couponInvalid("优惠券模板已停用")
	}
	if couponDeleted.Valid {
		return nil, couponInvalid("优惠券模板已删除")
	}
	if startsAt.Valid && now.Before(startsAt.Time) {
		return nil, couponInvalid("优惠券尚未到生效时间")
	}
	if expiresAt.Valid && !now.Before(expiresAt.Time) {
		return nil, couponInvalid("优惠券已过期")
	}

	coupon := &billing.Coupon{
		ID:                 couponID,
		Code:               code,
		DiscountType:       discountType,
		DiscountValueCents: discountValueCents,
		MinAmountCents:     minAmountCents,
		FirstOrderOnly:     firstOrderOnly,
	}
	if discountPercentBp.Valid {
		bp := discountPercentBp.Int32
		coupon.DiscountPercentBp = &bp
	}
	if maxDiscountCents.Valid {
		v := maxDiscountCents.Int64
		coupon.MaxDiscountAmountCents = &v
	}

	snapshot, serr := json.Marshal(map[string]any{
		"user_coupon_id":       userCouponID,
		"coupon_id":            couponID,
		"code":                 code,
		"name":                 name,
		"discount_type":        discountType,
		"discount_value_cents": discountValueCents,
		"used_at":              now.UTC().Format(time.RFC3339),
	})
	if serr != nil {
		return nil, fmt.Errorf("adapter: 序列化券使用快照失败: %w", serr)
	}
	return &billing.CouponResolution{Coupon: coupon, Code: code, Snapshot: snapshot}, nil
}

// IsFirstOrder 报告该用户是否尚无已支付订单。
//
// 「已支付」用 `status = 'paid'`：cancelled/refunded 不改变「曾经买过」的事实——
// 首单券的意图是拉新，不是「当前没有生效订单」。
func (r *BillingCouponResolver) IsFirstOrder(ctx context.Context, userID uint64) (bool, error) {
	if r == nil || r.db == nil {
		return false, errors.New("adapter: 优惠券仓储未初始化")
	}
	var n int64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, countPaidOrdersByUserSQL, userID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("adapter: 统计用户 %d 的已支付订单失败: %w", userID, err)
	}
	return n == 0, nil
}

// couponInvalid 构造券不可用的 422。
func couponInvalid(message string) error {
	return errs.New(errs.CodePLTValidationFailed, message).
		WithFields(errs.FieldError{Field: "user_coupon_id", Message: message})
}

// getCouponForOrderSQL 一次读齐「持券 + 模板」：分开两次读会留下
// 「读到持券可用、模板同时被停用」的窗口，且多一次往返。
const getCouponForOrderSQL = `
SELECT uc.status, uc.reserved_until, c.id,
       c.name, c.code, c.discount_type, c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents, c.first_order_only,
       c.status, c.deleted_at, c.starts_at, c.expires_at
FROM billing_user_coupons uc
JOIN billing_coupons c ON c.id = uc.coupon_id
WHERE uc.id = ? AND uc.user_id = ?`

const countPaidOrdersByUserSQL = `
SELECT COUNT(*) FROM billing_orders WHERE user_id = ? AND status = 'paid'`
