package services

// 流量包（traffic）三条端点：
//
//	GET  /client/services/{id}/traffic_packages          clientListServiceTrafficPackages
//	POST /client/services/{id}/traffic_packages/quotes   clientQuoteServiceTrafficPackage
//	POST /client/services/{id}/traffic_packages          clientCreateServiceTrafficPackageOrder
//
// # 数据来自两处，缺一不可
//
//  1. **上游**（经 `plugincall`）回答「这台机器现在能不能加流量、加多少」：
//     `GET /v1/hosts/{host}/actions/upgradeconfig` 返回的配置项里有流量那
//     一项（默认字段名 `flow_limit`），以及当前已用/已配额度。
//  2. **运营目录**（`TrafficPackageCatalogReader`）回答「卖多少钱」：
//     后台按商品分类/商品配置的「容量 → 价格」档位表。
//
// 两边按容量（GB）对齐。上游没有的档位不展示（卖了也交付不了），
// 目录没配价格的档位不展示（0 元账单没有支付入口）。
//
// # 为什么不像旧系统那样回退到 HTML 抓取
//
// 旧 `ServiceTrafficPackageService::loadTrafficPackageContext` 在
// `upgradeconfig` 不可用时会去抓上游的 `servicedetail?action=flowpacket`
// 页面并解析 HTML 表格。HTML 解析对上游模板改版零容忍，且会把
// 「读失败」伪装成「这个服务不支持流量包」。新实现只有结构化 JSON
// 一条路径：拿不到就是 502/503，不猜、不抓页面。
//
// # 下单
//
// 账单类型固定 `upgrade`（契约明文：「生成 upgrade 类账单」）。资金计算走
// `pricing.go` 的单一实现（目录价 → 会员折扣 → 券），落单走
// `OrderPlacer`（订单 + 账单同事务 + 幂等键）。
//
// **支付成功后的上游履约不在本批**：`billing` 侧的支付成功钩子尚未接线到
// services 域，本批只保证「钱和单对得上」。见 coordinatorTodo。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// ── 运营配置 ───────────────────────────────────────────────────────────

// TrafficPackageConfig 是后台「流量包」分组开关（旧 `getTrafficPackageConfig`）。
//
// 键名与旧系统 `SettingService::defaultTrafficPackageConfig` 一致，
// 默认值也一致（enabled=true、option_field=flow_limit、关键字「流量」、
// 两种模式都允许）——运营没改过配置时行为必须与旧系统相同。
type TrafficPackageConfig struct {
	// Enabled 为 false 时整个流量包功能关闭（列表返回空、报价/下单 409）。
	Enabled bool
	// OptionField 是上游配置项里「流量额度」那一项的字段名。
	OptionField string
	// OptionKeyword 是字段名对不上时的兜底关键字（匹配配置项名称）。
	OptionKeyword string
	// AllowChoiceMode / AllowQuantityMode 控制两种档位形态是否可售。
	AllowChoiceMode   bool
	AllowQuantityMode bool
}

// DefaultTrafficPackageConfig 返回与旧系统一致的默认配置。
func DefaultTrafficPackageConfig() *TrafficPackageConfig {
	return &TrafficPackageConfig{
		Enabled:           true,
		OptionField:       "flow_limit",
		OptionKeyword:     "流量",
		AllowChoiceMode:   true,
		AllowQuantityMode: true,
	}
}

// TrafficPackageCatalogEntry 是运营配置的一个可售档位。
//
// `TargetGB` 是档位的容量（GB），也是与上游 `configoption` 对齐的唯一键：
// 上游的范围型配置项按数量提交，选择型配置项按子项容量匹配。
type TrafficPackageCatalogEntry struct {
	// CategoryID 是该档位适用的三级商品分类（0 表示不限）。
	CategoryID uint64
	// ProductType 是该档位适用的商品类型（空串表示不限）。
	ProductType string
	// ProductIDs 非空时只对这些商品生效。
	ProductIDs []uint64
	// Label 是展示名（空则由容量自动生成，如 `100G`）。
	Label string
	// TargetGB 是档位容量（GB），必须 > 0。
	TargetGB int64
	// PriceCents 是该档位的售价（分），必须 > 0。
	PriceCents int64
	// Enabled 为 false 的档位不下发。
	Enabled bool
	// SortOrder 越小越靠前。
	SortOrder int64
}

// TrafficPackageCatalogReader 读运营侧的流量包配置与可售目录。
//
// 实现方（`cmd/adapter`）读 `platform_settings`：
//
//	traffic_package        → 开关与匹配策略
//	traffic_package_catalog → items JSON 数组
//
// 两条都是**跨域只读**，因此定义在本域、由适配器注入。
type TrafficPackageCatalogReader interface {
	// ReadConfig 读开关；无配置时返回 `DefaultTrafficPackageConfig()`。
	ReadConfig(ctx context.Context) (*TrafficPackageConfig, error)
	// ReadCatalog 返回**已按该服务的分类/商品过滤**的可售档位。
	//
	// 实现方负责分类继承（三级分组向上取二级分组）与商品白名单过滤；
	// 本域只按 `Enabled`、容量与价格做第二道过滤。
	ReadCatalog(ctx context.Context, svc *Service) ([]TrafficPackageCatalogEntry, error)
}

// ── 对外类型 ───────────────────────────────────────────────────────────

// TrafficPackageOption 是契约 `TrafficPackageOption` 的领域表示。
//
// `ID` 对外编码为 `tp_<容量GB>`（见 `encodeTrafficPackageID`）：容量是
// 档位唯一稳定标识，运营调整排序或价格都不会改变它，客户端手里的 ID
// 不会突然指向另一个档位。
type TrafficPackageOption struct {
	ID           string
	Name         string
	TrafficGB    int64
	AmountCents  int64
	BillingCycle string
	// SortOrder 仅用于排序，不下发。
	SortOrder int64
}

// trafficPackageIDPrefix 是档位 ID 的前缀。
const trafficPackageIDPrefix = "tp_"

// encodeTrafficPackageID 把容量编码为对外 ID。
func encodeTrafficPackageID(targetGB int64) string {
	return trafficPackageIDPrefix + strconv.FormatInt(targetGB, 10)
}

// decodeTrafficPackageID 解析对外 ID。
//
// 接受 `tp_100` 与裸数字 `100` 两种写法（后者兼容按容量思考的调用方）；
// 其余一律 422——静默当成 0 会让「买 100G」变成「买了个不存在的档位」。
func decodeTrafficPackageID(raw, field string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空", field).
			WithFields(errs.FieldError{Field: field, Message: "必填"})
	}
	trimmed = strings.TrimPrefix(trimmed, trafficPackageIDPrefix)
	gb, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || gb <= 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 非法：%q", field, raw).
			WithFields(errs.FieldError{Field: field, Message: "必须是 " + trafficPackageIDPrefix + "<容量GB>"})
	}
	return gb, nil
}

// PriceQuote 是契约 `PriceQuote` 的领域表示（流量包与升降配共用）。
type PriceQuote struct {
	QuoteID             string
	ServiceID           uint64
	BillingCycle        string
	ListPriceCents      int64
	MemberDiscountCents int64
	DiscountCents       int64
	AmountCents         int64
	Currency            string
	ExpiresAt           time.Time
	// CouponCode 是本次报价所用券码（未用券为 nil）。
	//
	// **不下发**：契约 PriceQuote 没有该字段；它只用于下单时落账单快照
	// （对账与事后核销）。放进这里而不是在下单时重查一次：重查会在
	// 报价与下单之间引入「券已失效但金额未变」的不一致。
	CouponCode *string
}

// ── 上游读取 ───────────────────────────────────────────────────────────

// 流量包相关上游路径与超时。
const (
	// trafficUpgradeConfigPathFmt 是上游「配置项清单」端点（GET 读档位，POST 报价）。
	trafficUpgradeConfigPathFmt = "/v1/hosts/%s/actions/upgradeconfig"
	// trafficQueryTimeout 是查询类调用超时。
	trafficQueryTimeout = 10 * time.Second
	// trafficQuoteTimeout 是上游报价调用超时（比查询略长：上游要算价）。
	trafficQuoteTimeout = 15 * time.Second
)

// trafficSnapshot 是上游「流量现状」的裁剪视图。
type trafficSnapshot struct {
	// UsedGB 是已用量（GB）。
	UsedGB float64
	// LimitGB 是流量上限（GB）；0 表示不限量。
	LimitGB int64
	// Option 是匹配到的流量配置项；nil 表示上游没有可售档位。
	Option *upstreamConfigOption
}

// fetchTrafficSnapshot 读上游配置项并挑出流量那一项。
func (u *TrafficUseCase) fetchTrafficSnapshot(
	ctx context.Context, target *UpstreamTarget, cfg *TrafficPackageConfig,
) (*trafficSnapshot, error) {
	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "GET",
		Path:     fmt.Sprintf(trafficUpgradeConfigPathFmt, target.HostID),
		Timeout:  trafficQueryTimeout,
	})
	if err != nil {
		return nil, err
	}
	payload, _, perr := upstreamPayload(resp)
	if perr != nil {
		return nil, perr
	}

	// host 解不出来时按「当前额度未知」继续：额度只用于过滤「比现在还小」的
	// 档位与生成展示标签，缺它不应让整个流量包页面 500。记一条日志便于排障。
	var host map[string]json.RawMessage
	if rawHost := payload["host"]; len(rawHost) > 0 {
		if herr := json.Unmarshal(rawHost, &host); herr != nil {
			slog.WarnContext(ctx, "services: 上游 host 字段无法解析，按额度未知处理",
				slog.Uint64("plugin_id", target.Config.ID),
				slog.String("error", herr.Error()))
		}
	}
	snap := &trafficSnapshot{}
	if used, ok := numericFloat(host["bwusage"]); ok {
		snap.UsedGB = used
	}
	if limit, ok := numericInt(host["bwlimit"]); ok && limit > 0 {
		snap.LimitGB = limit
	}

	options := parseUpgradeConfigOptions(payload["options"])
	snap.Option = findTrafficOption(options, cfg)
	if snap.Option != nil {
		// 上游在配置项上也给当前值：与 host 上的取较大者，避免 host 缺字段时
		// 把「已经 100G 的机器」当成 0G 而重复卖同一档位。
		if snap.Option.CurrentQty > snap.LimitGB {
			snap.LimitGB = snap.Option.CurrentQty
		}
	}
	return snap, nil
}

// ── 用例 ───────────────────────────────────────────────────────────────

// TrafficUseCase 是流量包的列表/报价/下单用例。
type TrafficUseCase struct {
	services    ServiceRepository
	targets     UpstreamTargetReader
	client      *plugincall.Client
	catalog     TrafficPackageCatalogReader
	discounters *discounters
	placer      OrderPlacer
	clock       Clock
	quoteSeq    func() string
}

// TrafficDeps 是流量包用例的依赖集合。
type TrafficDeps struct {
	Services  ServiceRepository
	Targets   UpstreamTargetReader
	Client    *plugincall.Client
	Catalog   TrafficPackageCatalogReader
	Members   MemberDiscounter
	Coupons   CouponReader
	Discounts CouponDiscounter
	First     FirstOrderChecker
	Placer    OrderPlacer
	Clock     Clock
	QuoteSeq  func() string
}

// NewTrafficUseCase 构造。
//
// **必填**：Services / Targets / Client / Catalog / Placer。
// 会员折扣与券是可选能力，但券读取与券计算必须成对（见 pricing.go）。
func NewTrafficUseCase(deps *TrafficDeps) (*TrafficUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: TrafficDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: TrafficDeps.Services 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: TrafficDeps.Targets 不能为 nil（流量包需要上游目标）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: TrafficDeps.Client 不能为 nil（流量包需要调用上游插件）")
	case deps.Catalog == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: TrafficDeps.Catalog 不能为 nil（流量包售价无处读取）")
	case deps.Placer == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: TrafficDeps.Placer 不能为 nil（流量包下单必须能落单）")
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
	return &TrafficUseCase{
		services:    deps.Services,
		targets:     deps.Targets,
		client:      deps.Client,
		catalog:     deps.Catalog,
		discounters: newDiscounters(deps.Members, deps.Coupons, deps.Discounts, deps.First),
		placer:      deps.Placer,
		clock:       clock,
		quoteSeq:    seq,
	}, nil
}

// ensureTrafficPurchasable 校验服务状态是否允许购买流量包。
//
// 终止态与开通中拒绝（前者是终态凭据，后者上游还没有可操作的实例）；
// 运行中与暂停允许（暂停常因欠费，先买流量包再恢复是合理的运营路径）。
func ensureTrafficPurchasable(svc *Service) error {
	switch svc.Status {
	case StatusTerminated:
		return errStateConflict("服务已终止，不能购买流量包")
	case StatusProvisioning:
		return errStateConflict("服务正在开通中，暂不能购买流量包")
	case StatusActive, StatusSuspended, StatusFailed:
		return nil
	case "":
		return errs.New(errs.CodePLTInternal, "services: 服务状态为空（数据异常）")
	}
	return nil
}

// trafficTier 是一个「目录档位 + 上游配置项」的对齐结果。
type trafficTier struct {
	Entry        TrafficPackageCatalogEntry
	ConfigOption map[string]int64
	Label        string
}

// buildTiers 把运营目录与上游配置项对齐。
//
// 过滤规则（每条都是「宁可少卖」）：
//   - 目录项未启用 → 跳过；
//   - 价格 <= 0 → 跳过（0 元账单无法支付）；
//   - 容量 <= 当前已配额度 → 跳过（买一个比现在还小的额度没有意义，
//     上游也会拒绝）；
//   - 上游配置项里没有对应档位 → 跳过（卖了交付不了）。
//
// 同一容量只保留排序最靠前的一条（重复配置按「先配的赢」处理）。
func buildTiers(
	entries []TrafficPackageCatalogEntry, opt *upstreamConfigOption, currentGB int64,
) []trafficTier {
	out := make([]trafficTier, 0, len(entries))
	seen := make(map[int64]bool, len(entries))
	for _, e := range entries {
		if !e.Enabled || e.TargetGB <= 0 || e.PriceCents <= 0 {
			continue
		}
		if currentGB > 0 && e.TargetGB <= currentGB {
			continue
		}
		if seen[e.TargetGB] {
			continue
		}
		configOption, ok := buildConfigOption(opt, e.TargetGB)
		if !ok {
			continue
		}
		label := strings.TrimSpace(e.Label)
		if label == "" {
			label = formatTrafficAmount(e.TargetGB)
		}
		seen[e.TargetGB] = true
		out = append(out, trafficTier{Entry: e, ConfigOption: configOption, Label: label})
	}
	sortTrafficTiers(out)
	return out
}

// sortTrafficTiers 按 (SortOrder ASC, TargetGB ASC) 排序。
func sortTrafficTiers(tiers []trafficTier) {
	// 插入排序：档位通常 < 20 条，避免为一个排序引入额外依赖与分配。
	for i := 1; i < len(tiers); i++ {
		for j := i; j > 0; j-- {
			a, b := tiers[j-1].Entry, tiers[j].Entry
			if a.SortOrder < b.SortOrder || (a.SortOrder == b.SortOrder && a.TargetGB <= b.TargetGB) {
				break
			}
			tiers[j-1], tiers[j] = tiers[j], tiers[j-1]
		}
	}
}

// formatTrafficAmount 把 GB 格式化成人可读的容量。
//
//	1024 → "1TB"；100 → "100G"
func formatTrafficAmount(gb int64) string {
	if gb <= 0 {
		return "0G"
	}
	if gb >= 1024 && gb%1024 == 0 {
		return strconv.FormatInt(gb/1024, 10) + "TB"
	}
	return strconv.FormatInt(gb, 10) + "G"
}

// loadTrafficContext 是三个端点共用的「读服务 → 校验 → 配置 → 上游 → 档位」。
//
// 抽成一个方法而不是三处各写：三处的状态门槛、开关判定与档位对齐必须
// 逐字一致，否则会出现「列表能看到档位、下单说该档位不存在」。
func (u *TrafficUseCase) loadTrafficContext(
	ctx context.Context, serviceID, userID uint64,
) (*Service, *TrafficPackageConfig, *trafficSnapshot, []trafficTier, error) {
	svc, err := loadOwn(ctx, u.services, serviceID, userID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := ensureTrafficPurchasable(svc); err != nil {
		return nil, nil, nil, nil, err
	}

	cfg, err := u.catalog.ReadConfig(ctx)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("services: 读取流量包配置失败: %w", err)
	}
	if cfg == nil {
		cfg = DefaultTrafficPackageConfig()
	}
	if !cfg.Enabled {
		return nil, nil, nil, nil, errStateConflict("后台已关闭流量包购买功能")
	}

	entries, err := u.catalog.ReadCatalog(ctx, svc)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("services: 读取流量包目录失败: %w", err)
	}

	target, err := requiredTarget(ctx, u.targets, svc.ID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	snap, err := u.fetchTrafficSnapshot(ctx, target, cfg)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if snap.Option == nil {
		// 上游没有流量配置项：该服务不支持流量包（不是错误，是能力缺失）。
		return svc, cfg, snap, nil, nil
	}
	tiers := buildTiers(entries, snap.Option, snap.LimitGB)
	if len(tiers) == 0 && len(entries) == 0 {
		// 运营一个档位都没配：与服务不支持同形（空列表），不报错。
		slog.WarnContext(ctx, "services: 流量包目录为空",
			slog.Uint64("service_id", svc.ID))
	}
	return svc, cfg, snap, tiers, nil
}

// List 返回可售档位。
//
// 空切片（非 nil）表示「当前没有可售档位」，这是正常状态：服务不支持流量包
// 或运营没配档位都会走到这里。返回 404/500 会让前端把「没得买」渲染成故障。
func (u *TrafficUseCase) List(
	ctx context.Context, serviceID, userID uint64,
) ([]TrafficPackageOption, error) {
	_, _, _, tiers, err := u.loadTrafficContext(ctx, serviceID, userID)
	if err != nil {
		return nil, err
	}
	out := make([]TrafficPackageOption, 0, len(tiers))
	for _, t := range tiers {
		out = append(out, TrafficPackageOption{
			ID:           encodeTrafficPackageID(t.Entry.TargetGB),
			Name:         t.Label,
			TrafficGB:    t.Entry.TargetGB,
			AmountCents:  t.Entry.PriceCents,
			BillingCycle: cycleOnetime,
			SortOrder:    t.Entry.SortOrder,
		})
	}
	return out, nil
}

// TrafficQuoteInput 是流量包报价入参。
type TrafficQuoteInput struct {
	ServiceID        uint64
	UserID           uint64
	TrafficPackageID string
	UserCouponID     *uint64
}

// Quote 计算流量包报价。
//
// 金额只来自运营目录（不调用上游报价）：上游的范围型配置项按数量计价，
// 其单价是供应商结算价，不是我方售价——拿它当售价会直接把成本价卖给用户。
func (u *TrafficUseCase) Quote(ctx context.Context, in *TrafficQuoteInput) (*PriceQuote, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "报价入参不能为 nil")
	}
	targetGB, err := decodeTrafficPackageID(in.TrafficPackageID, "traffic_package_id")
	if err != nil {
		return nil, err
	}
	svc, _, _, tiers, err := u.loadTrafficContext(ctx, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	tier, ok := findTier(tiers, targetGB)
	if !ok {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"所选流量包档位不可售（可能已下架或低于当前额度）").
			WithFields(errs.FieldError{Field: "traffic_package_id", Message: "不可售"})
	}

	qc, err := u.discounters.loadQuoteContext(ctx, in.UserID, in.UserCouponID)
	if err != nil {
		return nil, err
	}
	amount, err := u.discounters.price(ctx, svc.UserID, svc.ProductID, tier.Entry.PriceCents, qc)
	if err != nil {
		return nil, err
	}
	return &PriceQuote{
		QuoteID:             u.quoteSeq(),
		ServiceID:           svc.ID,
		BillingCycle:        cycleOnetime,
		ListPriceCents:      amount.ListPriceCents,
		MemberDiscountCents: amount.MemberDiscountCents,
		DiscountCents:       amount.DiscountCents,
		AmountCents:         amount.AmountCents,
		Currency:            currencyCNY,
		ExpiresAt:           u.clock().UTC().Add(quoteTTLDefault),
		CouponCode:          amount.CouponCode,
	}, nil
}

// findTier 按容量找档位。
func findTier(tiers []trafficTier, targetGB int64) (trafficTier, bool) {
	for _, t := range tiers {
		if t.Entry.TargetGB == targetGB {
			return t, true
		}
	}
	return trafficTier{}, false
}

// TrafficOrderInput 是流量包下单入参。
type TrafficOrderInput struct {
	ServiceID        uint64
	UserID           uint64
	TrafficPackageID string
	QuoteID          *string
	IdempotencyKey   string
}

// Create 创建流量包订单与账单。
//
// 金额**重新计算**：请求里的 `quote_id` 只作展示锚点，不用于锁价——
// 报价与下单之间运营可能改价，以报价为准等于给了「持有旧价」的后门。
//
// # 契约缺口：下单不能带券（见 coordinatorTodo）
//
// `clientCreateServiceTrafficPackageOrder` 的请求体只有 `traffic_package_id`
// 与 `quote_id`，**没有** `user_coupon_id`，而报价端点有。因此「报价时用券
// 看到 45 元、下单却按 50 元」是当前契约下的必然结果。本实现尊从契约
// （下单不收券字段），并把缺口登记到 coordinatorTodo：契约补上
// `user_coupon_id` 后，把这里的 `nil` 换成入参即可，金额计算路径已就绪。
func (u *TrafficUseCase) Create(ctx context.Context, in *TrafficOrderInput) (*PlacedOrder, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "下单入参不能为 nil")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"缺少 Idempotency-Key（流量包下单是资金类写操作）")
	}
	targetGB, err := decodeTrafficPackageID(in.TrafficPackageID, "traffic_package_id")
	if err != nil {
		return nil, err
	}

	// **只读一次上游**：报价与下单的门槛/档位必须来自同一份快照，
	// 分两次读会让「列表里刚看到 500G、下单时上游刚好下架」变成一次
	// 无解释的失败；也让一次下单只付一次上游往返的延迟。
	svc, _, _, tiers, err := u.loadTrafficContext(ctx, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	tier, ok := findTier(tiers, targetGB)
	if !ok {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"所选流量包档位不可售（可能已下架或低于当前额度）").
			WithFields(errs.FieldError{Field: "traffic_package_id", Message: "不可售"})
	}

	qc, err := u.discounters.loadQuoteContext(ctx, in.UserID, nil)
	if err != nil {
		return nil, err
	}
	amount, err := u.discounters.price(ctx, svc.UserID, svc.ProductID, tier.Entry.PriceCents, qc)
	if err != nil {
		return nil, err
	}
	if amount.AmountCents <= 0 {
		return nil, errStateConflict("流量包应付金额为 0，无法生成账单")
	}

	snapshot, err := marshalTrafficSnapshot(svc, tier)
	if err != nil {
		return nil, err
	}
	order, err := u.placer.Place(ctx, &PlaceOrderInput{
		UserID:              svc.UserID,
		ProductID:           svc.ProductID,
		ServiceID:           svc.ID,
		Type:                "upgrade",
		BillingCycle:        cycleOnetime,
		Quantity:            1,
		AmountCents:         amount.ListPriceCents,
		MemberDiscountCents: amount.MemberDiscountCents,
		DiscountCents:       amount.DiscountCents,
		CouponCode:          amount.CouponCode,
		ProductSnapshot:     snapshot,
		IdempotencyKey:      in.IdempotencyKey,
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

// marshalTrafficSnapshot 冻结下单快照。
//
// `kind` 是履约分流的关键：流量包与主机升降配同为 `type=upgrade` 的账单，
// 后续支付成功钩子必须靠它区分该调哪个上游动作（旧系统写在
// `config_pricing_snapshot.meta.kind`，新库没有该列，因此进订单快照）。
// **不含任何凭据**：只有容量、配置项与价格。上游主机 ID 不在快照里——
// 履约时由 `UpstreamTargetReader` 按 service_id 重新解析，把主机 ID 冻结
// 在快照里反而会在实例迁移上游后指向旧主机。
func marshalTrafficSnapshot(svc *Service, tier trafficTier) ([]byte, error) {
	payload := map[string]any{
		"kind":          "traffic_package",
		"product_id":    svc.ProductID,
		"service_id":    svc.ID,
		"target_gb":     tier.Entry.TargetGB,
		"target_label":  tier.Label,
		"price_cents":   tier.Entry.PriceCents,
		"configoption":  tier.ConfigOption,
		"billing_cycle": cycleOnetime,
		"captured_at":   time.Now().UTC().Format(time.RFC3339),
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("services: 序列化流量包下单快照失败: %w", err)
	}
	return buf, nil
}
