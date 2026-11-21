package services

// 升降配两条端点：
//
//	GET  /client/services/{id}/upgrades  clientPreviewServiceUpgrade
//	POST /client/services/{id}/upgrades  clientCreateServiceUpgrade
//
// # 定价口径（本文件最需要说清的部分）
//
// 售价来自**我方目录**：目标商品（`target_spec_id` = `catalog_products.id`）
// 在服务当前计费周期上的目录价，再按 `pricing.go` 的统一顺序减会员折扣与券。
// 上游报价（`POST /v1/hosts/{host}/actions/upgrade`）**只用于验证目标档位
// 上游可售**，不参与定价：上游返回的是供应商侧的结算价，拿它当售价等于成本价直销。
//
// # 与旧系统的差异（必须显式记录）
//
// 旧 `ServiceUpgradeService` 直接按上游报价金额开账单，因此天然带「按剩余周期
// 折抵」。新实现按目标商品整周期目录价计费，**不做折抵**：
// `prorated_credit_cents` 恒为 0。原因是新库没有「升级定价规则」的落点，
// 而折算比例属于账务规则，不能凭一个拍板的系数写进代码（折算错一次就是
// 全体升级用户少收或多收）。补齐方式见 coordinatorTodo：运营为商品配置
// 升级价目表（或给出明确的折算公式）后，把 `proratedCreditCents` 的计算
// 换成读那张表即可，端点形状不变。
//
// # 一次性计费
//
// `onetime` 没有「周期价」可比：目标商品在该周期上通常没有定价。
// 预览与下单都返回 409，而不是拿月付价顶上——那会让用户看到的价格与
// 实际扣费（如果有）对不上。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// ── 跨域读契约 ─────────────────────────────────────────────────────────

// UpgradeTarget 是「升级到哪个规格」的解析结果。
//
// `UpstreamProductID` 是上游侧的商品 ID：只有上游能回答「这台机器能不能
// 升级到这个商品」。它由适配器从 `catalog_product_upstream_bindings`
// 解析，本域不 import catalog。
type UpgradeTarget struct {
	// ProductID 是目标商品 ID（= 契约的 target_spec_id）。
	ProductID uint64
	// Name 是展示名（自定义展示名优先）。
	Name string
	// UpstreamProductID 是目标商品的上游商品 ID。
	UpstreamProductID string
}

// UpgradeTargetReader 解析升级目标。
//
// 实现方必须：
//   - 目标商品不存在/已软删 → `ErrUpgradeTargetNotFound`（对外 422）；
//   - 目标商品没有启用的上游绑定 → `ErrUpstreamNotConfigured`（对外 503，
//     因为缺的是部署侧绑定，重试不会好）；
//   - **不解析、不记录任何凭据**。
type UpgradeTargetReader interface {
	ResolveUpgradeTarget(ctx context.Context, targetSpecID uint64) (*UpgradeTarget, error)
}

// ErrUpgradeTargetNotFound 表示目标规格不存在或不可售（对外 422）。
//
// 用哨兵而不是直接构造业务错误：适配器只应该知道「没有这一行」这个存储
// 事实，HTTP 语义（422 而非 404）由服务层决定，测试也能用 errors.Is 断言。
var ErrUpgradeTargetNotFound = errors.New("services: 目标规格不存在或已下架")

// ── 上游 ───────────────────────────────────────────────────────────────

// upgradePreviewPathFmt 是上游升降配预览端点（POST 传目标商品与周期）。
const upgradePreviewPathFmt = "/v1/hosts/%s/actions/upgrade"

// upgradePreviewTimeout 是上游预览超时（要算价，给得比查询略宽）。
const upgradePreviewTimeout = 15 * time.Second

// upstreamUpgradeQuote 是上游预览的裁剪结果。
//
// `AmountCents` 是上游报价金额（分）。**只作诊断与「上游确实认这个目标」的
// 证据**，不进我方定价，也不落库（供应商成本不该出现在客户可读的快照里）。
type upstreamUpgradeQuote struct {
	AmountCents int64
}

// previewUpstreamUpgrade 调上游预览，验证目标档位可升级。
func (u *UpgradeUseCase) previewUpstreamUpgrade(
	ctx context.Context, target *UpstreamTarget, upstreamProductID, cycle string,
) (*upstreamUpgradeQuote, error) {
	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "POST",
		Path:     fmt.Sprintf(upgradePreviewPathFmt, target.HostID),
		Body: map[string]any{
			"product_id":   upstreamProductID,
			"billingcycle": cycle,
		},
		Timeout: upgradePreviewTimeout,
	})
	if err != nil {
		return nil, err
	}
	payload, _, perr := upstreamPayload(resp)
	if perr != nil {
		return nil, perr
	}
	// 金额解析失败**不阻断预览**：上游会以不同形状返回报价（有时只给文字），
	// 而「上游接受这个目标」这个事实已经从业务状态码得到了。
	quote := &upstreamUpgradeQuote{}
	if cents, aerr := upstreamAmountCents(payload); aerr == nil {
		quote.AmountCents = cents
	}
	return quote, nil
}

// ── 对外类型 ───────────────────────────────────────────────────────────

// UpgradeQuote 是契约 `UpgradeQuote` 的领域表示。
type UpgradeQuote struct {
	PriceQuote
	TargetSpecID      uint64
	TargetSpecSummary string
	// ProratedCreditCents 恒为 0（本批不做按剩余周期折抵，见文件头）。
	ProratedCreditCents int64
}

// ── 用例 ───────────────────────────────────────────────────────────────

// UpgradeUseCase 是升降配预览与下单用例。
type UpgradeUseCase struct {
	services     ServiceRepository
	targets      UpstreamTargetReader
	upgradeSpecs UpgradeTargetReader
	pricing      ProductPricingReader
	client       *plugincall.Client
	discounters  *discounters
	placer       OrderPlacer
	clock        Clock
	quoteSeq     func() string
}

// UpgradeDeps 是升降配用例的依赖集合。
type UpgradeDeps struct {
	Services     ServiceRepository
	Targets      UpstreamTargetReader
	UpgradeSpecs UpgradeTargetReader
	Pricing      ProductPricingReader
	Client       *plugincall.Client
	Members      MemberDiscounter
	Coupons      CouponReader
	Discounts    CouponDiscounter
	First        FirstOrderChecker
	Placer       OrderPlacer
	Clock        Clock
	QuoteSeq     func() string
}

// NewUpgradeUseCase 构造。
//
// **必填**：Services / Targets / UpgradeSpecs / Pricing / Client / Placer。
func NewUpgradeUseCase(deps *UpgradeDeps) (*UpgradeUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpgradeDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpgradeDeps.Services 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpgradeDeps.Targets 不能为 nil（升降配需要上游目标）")
	case deps.UpgradeSpecs == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpgradeDeps.UpgradeSpecs 不能为 nil（目标规格无处解析）")
	case deps.Pricing == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpgradeDeps.Pricing 不能为 nil（升降配必须能读到目标定价）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpgradeDeps.Client 不能为 nil（升降配需要调用上游插件）")
	case deps.Placer == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpgradeDeps.Placer 不能为 nil（升降配下单必须能落单）")
	case (deps.Coupons == nil) != (deps.Discounts == nil):
		return nil, errs.New(errs.CodePLTInternal,
			"services: Coupons 与 Discounts 必须同时注入或同时为 nil")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	seq := deps.QuoteSeq
	if seq == nil {
		seq = defaultQuoteSeq(clock)
	}
	return &UpgradeUseCase{
		services:     deps.Services,
		targets:      deps.Targets,
		upgradeSpecs: deps.UpgradeSpecs,
		pricing:      deps.Pricing,
		client:       deps.Client,
		discounters:  newDiscounters(deps.Members, deps.Coupons, deps.Discounts, deps.First),
		placer:       deps.Placer,
		clock:        clock,
		quoteSeq:     seq,
	}, nil
}

// ensureUpgradable 校验服务状态与计费周期是否允许升降配。
func ensureUpgradable(svc *Service) error {
	switch svc.Status {
	case StatusTerminated:
		return errStateConflict("服务已终止，不能升降配")
	case StatusProvisioning:
		return errStateConflict("服务正在开通中，暂不能升降配")
	case StatusActive, StatusSuspended, StatusFailed:
	case "":
		return errs.New(errs.CodePLTInternal, "services: 服务状态为空（数据异常）")
	}
	if strings.TrimSpace(svc.BillingCycle) == "" {
		return errs.Newf(errs.CodePLTInternal, "服务 %d 的计费周期为空，无法定价", svc.ID)
	}
	if svc.BillingCycle == cycleOnetime {
		return errStateConflict("一次性计费的服务不支持升降配")
	}
	return nil
}

// UpgradePreviewInput 是升降配预览入参。
//
// 不复用 renewal.go 的 `PreviewInput`：两者字段集合不同（那个按计费周期，
// 这个按目标商品），共用一个类型会让调用方以为某个字段是必填的。
type UpgradePreviewInput struct {
	ServiceID uint64
	UserID    uint64
	// TargetSpecID 是契约的 target_spec_id（目标商品 ID）。
	TargetSpecID uint64
	// UserCouponID 只在**下单**时可能有值；预览端点契约没有该参数。
	UserCouponID *uint64
}

// Preview 计算升降配报价。
func (u *UpgradeUseCase) Preview(ctx context.Context, in *UpgradePreviewInput) (*UpgradeQuote, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "预览入参不能为 nil")
	}
	if in.TargetSpecID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "target_spec_id 必填").
			WithFields(errs.FieldError{Field: "target_spec_id", Message: "必填"})
	}
	svc, err := loadOwn(ctx, u.services, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	if uerr := ensureUpgradable(svc); uerr != nil {
		return nil, uerr
	}

	spec, err := u.upgradeSpecs.ResolveUpgradeTarget(ctx, in.TargetSpecID)
	if err != nil {
		return nil, err
	}
	if spec == nil || spec.ProductID == 0 {
		return nil, ErrUpgradeTargetNotFound
	}
	if spec.ProductID == svc.ProductID {
		return nil, errStateConflict("目标规格与当前规格相同，无需升降配")
	}
	if strings.TrimSpace(spec.UpstreamProductID) == "" {
		return nil, fmt.Errorf("%w: 目标商品 %d 缺上游商品 ID",
			ErrUpstreamNotConfigured, spec.ProductID)
	}

	product, err := u.pricing.ReadPricing(ctx, spec.ProductID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取目标商品定价失败: %w", err)
	}
	if product == nil {
		return nil, ErrUpgradeTargetNotFound
	}
	cycle := svc.BillingCycle
	unit, ok := product.PricingCents[cycle]
	if !ok || unit <= 0 {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"目标规格不支持按 %s 周期购买", cycle).WithFields(
			errs.FieldError{Field: "target_spec_id", Message: "该周期无定价"})
	}

	// 上游校验：目标档位必须在上游可升级。失败即整体失败——
	// 给用户报一个「能升级」的价、下单后上游拒绝，比一开始就拒绝更糟。
	target, err := requiredTarget(ctx, u.targets, svc.ID)
	if err != nil {
		return nil, err
	}
	if _, qerr := u.previewUpstreamUpgrade(ctx, target, spec.UpstreamProductID, cycle); qerr != nil {
		return nil, qerr
	}

	qc, err := u.discounters.loadQuoteContext(ctx, in.UserID, in.UserCouponID)
	if err != nil {
		return nil, err
	}
	amount, err := u.discounters.price(ctx, svc.UserID, spec.ProductID, unit, qc)
	if err != nil {
		return nil, err
	}

	return &UpgradeQuote{
		PriceQuote: PriceQuote{
			QuoteID:             u.quoteSeq(),
			ServiceID:           svc.ID,
			BillingCycle:        cycle,
			ListPriceCents:      amount.ListPriceCents,
			MemberDiscountCents: amount.MemberDiscountCents,
			DiscountCents:       amount.DiscountCents,
			AmountCents:         amount.AmountCents,
			Currency:            currencyCNY,
			ExpiresAt:           u.clock().UTC().Add(quoteTTLDefault),
			CouponCode:          amount.CouponCode,
		},
		TargetSpecID:        spec.ProductID,
		TargetSpecSummary:   strings.TrimSpace(spec.Name),
		ProratedCreditCents: 0,
	}, nil
}

// UpgradeOrderInput 是升降配下单入参。
type UpgradeOrderInput struct {
	ServiceID      uint64
	UserID         uint64
	TargetSpecID   uint64
	QuoteID        *string
	UserCouponID   *uint64
	IdempotencyKey string
}

// Create 创建升降配订单与账单。
//
// 金额**重新计算**（`quote_id` 只作展示锚点）：报价与下单之间商品可能改价，
// 以报价为准等于给了「持有旧价」的后门。
func (u *UpgradeUseCase) Create(ctx context.Context, in *UpgradeOrderInput) (*PlacedOrder, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "下单入参不能为 nil")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"缺少 Idempotency-Key（升降配下单是资金类写操作）")
	}
	quote, err := u.Preview(ctx, &UpgradePreviewInput{
		ServiceID:    in.ServiceID,
		UserID:       in.UserID,
		TargetSpecID: in.TargetSpecID,
		UserCouponID: in.UserCouponID,
	})
	if err != nil {
		return nil, err
	}
	if quote.AmountCents <= 0 {
		return nil, errStateConflict("升降配应付金额为 0，无法生成账单")
	}

	svc, err := loadOwn(ctx, u.services, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	product, err := u.pricing.ReadPricing(ctx, quote.TargetSpecID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取目标商品定价失败: %w", err)
	}
	if product == nil || len(product.Snapshot) == 0 {
		return nil, errs.Newf(errs.CodePLTInternal,
			"目标商品 %d 缺少快照，无法在下单时冻结价格", quote.TargetSpecID)
	}
	snapshot, err := marshalUpgradeSnapshot(svc, quote, product)
	if err != nil {
		return nil, err
	}

	order, err := u.placer.Place(ctx, &PlaceOrderInput{
		UserID:              svc.UserID,
		ProductID:           quote.TargetSpecID,
		ServiceID:           svc.ID,
		Type:                "upgrade",
		BillingCycle:        quote.BillingCycle,
		Quantity:            1,
		AmountCents:         quote.ListPriceCents,
		MemberDiscountCents: quote.MemberDiscountCents,
		DiscountCents:       quote.DiscountCents,
		CouponCode:          quote.CouponCode,
		UserCouponID:        in.UserCouponID,
		ProductSnapshot:     snapshot,
		IdempotencyKey:      in.IdempotencyKey,
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

// marshalUpgradeSnapshot 冻结升降配下单快照。
//
// `kind=host_upgrade` 与流量包的 `kind=traffic_package` 同为 `type=upgrade`
// 账单的履约分流依据。**不含供应商报价**（上游金额只作诊断，不进快照）。
func marshalUpgradeSnapshot(svc *Service, quote *UpgradeQuote, product *ProductPricing) ([]byte, error) {
	payload := map[string]any{
		"kind":                  "host_upgrade",
		"product_id":            quote.TargetSpecID,
		"service_id":            svc.ID,
		"source_product_id":     svc.ProductID,
		"target_spec_summary":   quote.TargetSpecSummary,
		"billing_cycle":         quote.BillingCycle,
		"list_price_cents":      quote.ListPriceCents,
		"prorated_credit_cents": quote.ProratedCreditCents,
		"captured_at":           time.Now().UTC().Format(time.RFC3339),
	}
	if len(product.Snapshot) > 0 {
		payload["target_product_snapshot"] = json.RawMessage(product.Snapshot)
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("services: 序列化升降配下单快照失败: %w", err)
	}
	return buf, nil
}
