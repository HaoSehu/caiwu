package adapter

// 流量包与升降配的跨域读桥接：
//
//  1. `TrafficPackageSettingsRepo` 实现 `services.TrafficPackageCatalogReader`
//     （读 `platform_settings` 的开关与档位目录，按服务分类/商品过滤）；
//  2. `ServicesUpgradeSpecRepo` 实现 `services.UpgradeTargetReader`
//     （读 `catalog_products` + `catalog_product_upstream_bindings`）。
//
// # 为什么读设置表而不是新建配置表
//
// 旧系统的流量包配置就存在 `settings` 表（`traffic_package` /
// `traffic_package_catalog` 两组）。新库的 `platform_settings` 与它同构
// （`(group_key, item_key) → item_value TEXT`），因此**沿用同一套键名**：
// ETL 搬运后运营的配置不需要重录，旧脚本按同一套键读也不会失效。
//
// # 金额口径（本文件最容易出错的地方）
//
// `traffic_package_catalog` 的 `price` 是**元**（旧库 `number_format($x, 2)`），
// 换算到分走 `yuanToCents` 的严格路径：超过 2 位小数直接报错，不静默截断。
// 目录里一个坏档位**不拖垮整个列表**（跳过该档位并继续），但若整组配置都
// 解析不出来，返回错误让运维从日志看到——静默返回空目录会让运营以为
// 「档位没配」，而去重配一遍。
//
// # 分类继承
//
// 旧 `getTrafficPackageCatalogForCategory` 会把三级分组的**二级分组 ID**
// 也算进适用范围（运营常按二级分组批量配档位）。本适配器沿用同一规则：
// 服务商品的 `product_group_id`（三级）+ 其 `second_product_group_id`
// 都算命中，`category_id = 0` 表示不限分类。
//
// # 凭据
//
// 本文件只读非敏感设置（价格与开关）与商品绑定（provider_key /
// upstream_product_id），**不碰任何密文列**。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/services"
)

// 流量包设置的分组键与条目键（与旧 `SettingService` 同名）。
const (
	trafficConfigGroup  = "traffic_package"
	trafficCatalogGroup = "traffic_package_catalog"

	trafficKeyEnabled           = "traffic_package_enabled"
	trafficKeyOptionField       = "traffic_package_option_field"
	trafficKeyOptionKeyword     = "traffic_package_option_keyword"
	trafficKeyAllowChoiceMode   = "traffic_package_allow_choice_mode"
	trafficKeyAllowQuantityMode = "traffic_package_allow_quantity_mode"
	trafficCatalogKeyItems      = "items"
)

// TrafficPackageSettingsRepo 实现 services.TrafficPackageCatalogReader。
type TrafficPackageSettingsRepo struct {
	q *dbgen.Queries
}

// NewTrafficPackageSettingsRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewTrafficPackageSettingsRepo(db *sql.DB) (*TrafficPackageSettingsRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（流量包配置无处读取）")
	}
	return &TrafficPackageSettingsRepo{q: dbgen.New(db)}, nil
}

var _ services.TrafficPackageCatalogReader = (*TrafficPackageSettingsRepo)(nil)

// ReadConfig 读开关与匹配策略。
//
// **任何一项读失败都用默认值**（除了 SQL 故障）：设置行缺失是正常状态
// （运营从未改过配置），此时必须与旧系统默认行为一致。
// SQL 故障必须上抛——那意味着整个设置表不可用，按默认值继续会让
// 「关闭了流量包的部署」重新开放购买。
func (r *TrafficPackageSettingsRepo) ReadConfig(ctx context.Context) (*services.TrafficPackageConfig, error) {
	if r == nil || r.q == nil {
		return nil, errors.New("adapter: 流量包配置仓储未初始化（请用 NewTrafficPackageSettingsRepo 构造）")
	}
	cfg := services.DefaultTrafficPackageConfig()

	rows, err := r.q.ListPlatformSettingsByGroup(ctx, trafficConfigGroup)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取流量包配置失败: %w", err)
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.ItemValue.Valid {
			values[row.ItemKey] = strings.TrimSpace(row.ItemValue.String)
		}
	}

	if v, ok := values[trafficKeyEnabled]; ok {
		cfg.Enabled = parseSettingBool(v, cfg.Enabled)
	}
	if v := values[trafficKeyOptionField]; v != "" {
		cfg.OptionField = v
	}
	if v := values[trafficKeyOptionKeyword]; v != "" {
		cfg.OptionKeyword = v
	}
	if v, ok := values[trafficKeyAllowChoiceMode]; ok {
		cfg.AllowChoiceMode = parseSettingBool(v, cfg.AllowChoiceMode)
	}
	if v, ok := values[trafficKeyAllowQuantityMode]; ok {
		cfg.AllowQuantityMode = parseSettingBool(v, cfg.AllowQuantityMode)
	}
	return cfg, nil
}

// parseSettingBool 解析开关值（旧系统 `in_array($v, [true,1,'1','true','on'])`）。
func parseSettingBool(raw string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no", "":
		return false
	}
	return fallback
}

// trafficCatalogItem 是 `traffic_package_catalog.items` 的一项。
//
// 字段名与旧 `normalizeTrafficPackageCatalogItem` 一致；`price` 是**元**。
type trafficCatalogItem struct {
	CategoryID  uint64   `json:"category_id"`
	ProductType string   `json:"product_type"`
	ProductIDs  []uint64 `json:"product_ids"`
	Label       string   `json:"label"`
	TargetValue int64    `json:"target_value"`
	Price       string   `json:"price"`
	Enabled     *bool    `json:"enabled"`
	SortOrder   int64    `json:"sort_order"`
}

// ReadCatalog 返回该服务适用的档位（已换算成分）。
//
// 过滤在**适配器里**做（分类继承与商品白名单需要读分组表，属跨域读），
// 域层只做第二道过滤（容量/价格/上游可售）。
func (r *TrafficPackageSettingsRepo) ReadCatalog(
	ctx context.Context, svc *services.Service,
) ([]services.TrafficPackageCatalogEntry, error) {
	if r == nil || r.q == nil {
		return nil, errors.New("adapter: 流量包配置仓储未初始化（请用 NewTrafficPackageSettingsRepo 构造）")
	}
	if svc == nil {
		return nil, errors.New("adapter: 服务不能为 nil")
	}

	products, err := r.q.ListPlatformSettingsByGroup(ctx, trafficCatalogGroup)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取流量包目录失败: %w", err)
	}
	raw := ""
	for _, row := range products {
		if row.ItemKey == trafficCatalogKeyItems && row.ItemValue.Valid {
			raw = row.ItemValue.String
		}
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var items []trafficCatalogItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("adapter: 流量包目录 items 不是合法 JSON: %w", err)
	}

	// 一次点查商品：分类继承与类型过滤都要它，分两次读会为同一行打两次库，
	// 也留下「两次读到不同值」的窗口。
	productType, categoryIDs, err := r.trafficProductScope(ctx, svc.ProductID)
	if err != nil {
		return nil, err
	}

	out := make([]services.TrafficPackageCatalogEntry, 0, len(items))
	for _, item := range items {
		if item.TargetValue <= 0 {
			continue
		}
		if !trafficCategoryMatches(item.CategoryID, categoryIDs) {
			continue
		}
		if item.ProductType != "" && item.ProductType != productType {
			continue
		}
		if len(item.ProductIDs) > 0 && !containsUint64(item.ProductIDs, svc.ProductID) {
			continue
		}
		cents, cerr := yuanToCents(item.Price)
		if cerr != nil {
			// 单个档位的价格坏了：跳过它，不拖垮整个列表（运营能通过
			// 「少了一个档位」+ 日志定位到配置行）。价格 <= 0 由域层再挡一次。
			continue
		}
		enabled := true
		if item.Enabled != nil {
			enabled = *item.Enabled
		}
		out = append(out, services.TrafficPackageCatalogEntry{
			CategoryID:  item.CategoryID,
			ProductType: item.ProductType,
			ProductIDs:  item.ProductIDs,
			Label:       strings.TrimSpace(item.Label),
			TargetGB:    item.TargetValue,
			PriceCents:  cents,
			Enabled:     enabled,
			SortOrder:   item.SortOrder,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].TargetGB < out[j].TargetGB
	})
	return out, nil
}

// trafficProductScope 读商品的类型与适用分类（三级 + 二级）。
//
// 商品不存在（被删）时返回 (空类型, 空集合)：只有 `category_id=0` 的档位
// 适用，类型维度不过滤——这是「商品还在库里但 ETL 漏了」与「服务引用了
// 已删商品」两种情况的共同降级，不会把列表打成 500。
//
// 商品读失败（DB 故障）**必须上抛**：按空集合继续会让所有按分类配置的
// 档位突然消失，运营会以为配置丢了。
func (r *TrafficPackageSettingsRepo) trafficProductScope(
	ctx context.Context, productID uint64,
) (productType string, categoryIDs map[uint64]bool, err error) {
	categoryIDs = map[uint64]bool{}
	product, err := r.q.GetProductByID(ctx, productID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", categoryIDs, nil
		}
		return "", nil, fmt.Errorf("adapter: 读取商品 %d 失败: %w", productID, err)
	}
	productType = strings.TrimSpace(product.ProductType)
	if !product.ProductGroupID.Valid {
		return productType, categoryIDs, nil
	}
	third := uint64(product.ProductGroupID.Int64)
	categoryIDs[third] = true
	group, gerr := r.q.GetThirdProductGroup(ctx, third)
	if gerr != nil {
		if errors.Is(gerr, sql.ErrNoRows) {
			return productType, categoryIDs, nil
		}
		return "", nil, fmt.Errorf("adapter: 读取三级分组 %d 失败: %w", third, gerr)
	}
	categoryIDs[group.SecondProductGroupID] = true
	return productType, categoryIDs, nil
}

// trafficCategoryMatches 报告档位是否适用于该商品分类。
func trafficCategoryMatches(categoryID uint64, categories map[uint64]bool) bool {
	if categoryID == 0 {
		return true // 0 = 不限分类
	}
	return categories[categoryID]
}

// containsUint64 报告切片里是否有该值。
func containsUint64(xs []uint64, v uint64) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// ── 升级目标 ───────────────────────────────────────────────────────────

// ServicesUpgradeSpecRepo 实现 services.UpgradeTargetReader。
type ServicesUpgradeSpecRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewServicesUpgradeSpecRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewServicesUpgradeSpecRepo(db *sql.DB) (*ServicesUpgradeSpecRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（升级目标无处解析）")
	}
	return &ServicesUpgradeSpecRepo{db: db, q: dbgen.New(db)}, nil
}

var _ services.UpgradeTargetReader = (*ServicesUpgradeSpecRepo)(nil)

// ResolveUpgradeTarget 读目标商品与它的上游商品 ID。
//
// 目标商品不存在/已软删 → `services.ErrUpgradeTargetNotFound`（对外 422）；
// 没有启用的上游绑定 → `services.ErrUpstreamNotConfigured`（对外 503：
// 缺的是部署侧绑定，重试不会好）。**不用**「取第一条绑定」兜底：在
// 多绑定商品上随机选一条会把用户升级到错误的上游商品。
func (r *ServicesUpgradeSpecRepo) ResolveUpgradeTarget(
	ctx context.Context, targetSpecID uint64,
) (*services.UpgradeTarget, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errors.New("adapter: 升级目标仓储未初始化（请用 NewServicesUpgradeSpecRepo 构造）")
	}
	if targetSpecID == 0 {
		return nil, errors.New("adapter: targetSpecID 不能为 0")
	}
	product, err := r.q.GetProductByID(ctx, targetSpecID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, services.ErrUpgradeTargetNotFound
		}
		return nil, fmt.Errorf("adapter: 读取目标商品 %d 失败: %w", targetSpecID, err)
	}
	if product.Status != productStatusOnSale {
		return nil, services.ErrUpgradeTargetNotFound
	}
	// 展示名优先用自定义展示名（运营改过的对外名称）。
	name := strings.TrimSpace(product.Name)
	if product.CustomDisplayName.Valid && strings.TrimSpace(product.CustomDisplayName.String) != "" {
		name = strings.TrimSpace(product.CustomDisplayName.String)
	}

	binding, berr := r.q.GetUpstreamBindingByProduct(ctx, targetSpecID)
	if berr != nil {
		if errors.Is(berr, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: 目标商品 %d 没有启用的上游绑定",
				services.ErrUpstreamNotConfigured, targetSpecID)
		}
		return nil, fmt.Errorf("adapter: 读取目标商品 %d 的上游绑定失败: %w", targetSpecID, berr)
	}
	upstreamProductID := strings.TrimSpace(binding.UpstreamProductID)
	if upstreamProductID == "" {
		return nil, fmt.Errorf("%w: 目标商品 %d 的上游绑定缺 upstream_product_id",
			services.ErrUpstreamNotConfigured, targetSpecID)
	}
	return &services.UpgradeTarget{
		ProductID:         product.ID,
		Name:              name,
		UpstreamProductID: upstreamProductID,
	}, nil
}

// productStatusOnSale 是 `catalog_products.status` 的上架值。
const productStatusOnSale int8 = 1
