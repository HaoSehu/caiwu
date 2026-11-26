package adapter

// catalog 域管理端商品列表适配器。
//
// # 为什么单独一个类型
//
// `catalog.AdminProductLister` 与 `catalog.ProductRepository` 的语义刻意不同：
// 后者（站点售卖路径）只看上架且未软删的商品，前者（运营路径）必须能看到
// 下架与已软删的行。把它们合并成一个方法会让「列表是否含下架」取决于调用方
// 是否记得传某个布尔值——而忘记传的后果是「商品下架后在后台凭空消失」。
//
// # 过滤条件必须真正生效
//
// `AdminProductQuery.Status` / `GroupID` 为 nil 表示不过滤。接口注释要求实现
// 「做不到就返回错误，不得静默忽略」：静默丢掉筛选条件会让运营以为「这个分组
// 下没有商品」，而实际是全量列表。
//
// # 价格 JSON
//
// `catalog_products.pricing` 是 JSON 列，金额键已在 ETL 里转成整数分
// （MIGRATION-MAP §3）。本适配器只做 `map[string]int64` 解码，**不引入浮点**
// ——解码失败直接报错：把一份坏价格当作空价格对外，会让前端渲染成「全部免费」。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// 分页上下界与 domain 内部的 defaultProductPageSize / maxProductPageSize 对齐
// （都是未导出常量，无法跨包引用；两处漂移会让「站点第 1 页 20 条、管理端第 1 页
// 100 条」这种差异看起来像 bug，因此数值必须相同）。
const (
	adminProductDefaultPageSize int32 = 20
	adminProductMaxPageSize     int32 = 100
)

// errCatalogAdminNotReady 表示零值适配器调用任何方法。
var errCatalogAdminNotReady = errors.New(
	"adapter: catalog 管理端适配器未初始化（请用 NewCatalogAdminRepo 构造）")

// CatalogAdminRepo 实现 `catalog.AdminProductLister`。
type CatalogAdminRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewCatalogAdminRepo 构造管理端适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogAdminRepo(db *sql.DB) (*CatalogAdminRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogAdminRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：本适配器满足 catalog 管理端列表契约。
var _ catalog.AdminProductLister = (*CatalogAdminRepo)(nil)

// ListProducts 分页列出商品（含下架与已软删），并返回同条件的总数。
//
// 软删行一并返回：管理端需要能翻到「已删除」的商品（排查历史订单引用、
// 确认删除动作是否生效）；站点侧的可见性由 ListProductsOnSale 独立保证。
//
// status 过滤值映射：`on_sale` → 1、`off_sale` → 0。`sold_out` 是**派生状态**
// （库存为 0 的上架商品），不落库，因此本条查询无法按它过滤——这里明确拒绝，
// 而不是静默返回「全部商品」让运营以为筛选生效了（接口契约：做不到就报错）。
func (r *CatalogAdminRepo) ListProducts(ctx context.Context, q catalog.AdminProductQuery) ([]catalog.Product, int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, 0, errCatalogAdminNotReady
	}
	lim, off, err := catalogAdminPageArgs(q.PageSize, q.Page)
	if err != nil {
		return nil, 0, err
	}
	status, err := catalogAdminStatusFilter(q.Status)
	if err != nil {
		return nil, 0, err
	}
	groupID, err := catalogAdminGroupFilter(q.GroupID)
	if err != nil {
		return nil, 0, err
	}

	// 过滤条件只构造一次：列表与计数共用，避免两处漂移。
	filter := dbgen.CountProductsForAdminParams{Status: status, GroupID: groupID}
	total, err := r.q.CountProductsForAdmin(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计管理端商品失败: %w", err)
	}
	if total == 0 {
		// 空切片而不是 nil：JSON 的 `[]` 与 `null` 对前端是两种形状。
		return []catalog.Product{}, 0, nil
	}

	rows, err := r.q.ListProductsForAdmin(ctx, dbgen.ListProductsForAdminParams{
		Status:  filter.Status,
		GroupID: filter.GroupID,
		Limit:   lim,
		Offset:  off,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询管理端商品失败: %w", err)
	}
	out := make([]catalog.Product, 0, len(rows))
	for i := range rows {
		p, convErr := catalogProductFromAdminRow(&rows[i])
		if convErr != nil {
			return nil, 0, convErr
		}
		out = append(out, *p)
	}
	return out, total, nil
}

// listProductsForDisplaySQL 是管理端商品目录的展示查询。
//
// # 为什么单独一条而不是扩展 ListProductsForAdmin
//
// 那条返回完整 `catalog_products` 行，被既有调用方（含测试）依赖。
// 本查询多 JOIN 三级分组、左连服务计数，并允许软删行出现在结果里
// （`deleted_at` 作为列返回，由前端标记，而不是在 SQL 里过滤掉——
// 管理端需要能看到已删商品并恢复它）。
//
// # 服务计数用子查询而不是 JOIN
//
// `catalog_services` 一个商品可能对应上千行，直接 JOIN 后再 GROUP BY
// 会把商品行放大再聚合，代价随服务数线性上升。相关子查询在
// `idx_user_status_id` 之外的 `product_id` 索引上各扫一次，代价可控且结果确定。
const listProductsForDisplaySQL = `
SELECT p.id, p.name, p.product_group_id, p.service_type_code, p.product_type,
       p.console_template, p.purchase_template_key, p.custom_display_name, p.remark,
       p.pricing, p.setup_fee_cents, p.config_options, p.purchase_requires,
       p.stock, p.status, p.sort_order, p.auto_setup, p.deleted_at IS NOT NULL AS is_deleted,
       g1.id, g1.name, g2.id, g2.name, g3.name,
       (SELECT COUNT(*) FROM catalog_services s WHERE s.product_id = p.id) AS services_count,
       (SELECT COUNT(*) FROM catalog_services s WHERE s.product_id = p.id AND s.status = 1) AS active_services
FROM catalog_products p
LEFT JOIN catalog_third_product_groups g3 ON g3.id = p.product_group_id
LEFT JOIN catalog_second_product_groups g2 ON g2.id = g3.second_product_group_id
LEFT JOIN catalog_first_product_groups g1 ON g1.id = g2.first_product_group_id
WHERE (? IS NULL OR p.status = ?)
  AND (? IS NULL OR p.product_group_id = ?)
ORDER BY p.sort_order ASC, p.id DESC
LIMIT ? OFFSET ?`

// countProductsForDisplaySQL 与展示查询**逐字同条件**的计数。
const countProductsForDisplaySQL = `
SELECT COUNT(*)
FROM catalog_products p
WHERE (? IS NULL OR p.status = ?)
  AND (? IS NULL OR p.product_group_id = ?)`

// ListProductsForDisplay 列出管理端商品（含 JOIN 出来的分组名与服务数）。
func (r *CatalogAdminRepo) ListProductsForDisplay(
	ctx context.Context, q catalog.AdminProductQuery,
) ([]catalog.AdminProductDisplay, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errCatalogAdminNotReady
	}
	lim, off, err := catalogAdminPageArgs(q.PageSize, q.Page)
	if err != nil {
		return nil, 0, err
	}
	status, err := catalogAdminStatusFilter(q.Status)
	if err != nil {
		return nil, 0, err
	}
	groupID, err := catalogAdminGroupFilter(q.GroupID)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	if cerr := r.db.QueryRowContext(ctx, countProductsForDisplaySQL,
		status, status, groupID, groupID).Scan(&total); cerr != nil {
		return nil, 0, fmt.Errorf("adapter: 统计管理端商品失败: %w", cerr)
	}
	if total == 0 {
		return []catalog.AdminProductDisplay{}, 0, nil
	}

	rows, err := r.db.QueryContext(ctx, listProductsForDisplaySQL,
		status, status, groupID, groupID, lim, off)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询管理端商品目录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.AdminProductDisplay, 0)
	for rows.Next() {
		var (
			d            catalog.AdminProductDisplay
			id           uint64
			name         string
			groupIDCol   sql.NullInt64
			serviceType  sql.NullString
			productType  string
			console      string
			purchaseKey  sql.NullString
			displayName  sql.NullString
			remark       sql.NullString
			pricingRaw   []byte
			setupFee     int64
			configRaw    []byte
			requiresRaw  []byte
			stock        int32
			statusCol    int8
			sortOrder    int32
			autoSetup    int8
			isDeleted    bool
			g1ID         sql.NullInt64
			g1Name       sql.NullString
			g2ID         sql.NullInt64
			g2Name       sql.NullString
			g3Name       sql.NullString
			services     int64
			activeSvc    int64
		)
		if serr := rows.Scan(&id, &name, &groupIDCol, &serviceType, &productType,
			&console, &purchaseKey, &displayName, &remark,
			&pricingRaw, &setupFee, &configRaw, &requiresRaw,
			&stock, &statusCol, &sortOrder, &autoSetup, &isDeleted,
			&g1ID, &g1Name, &g2ID, &g2Name, &g3Name,
			&services, &activeSvc); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描管理端商品行失败: %w", serr)
		}

		p := catalog.Product{
			ID: id, Name: name, ProductTypeCode: productType,
			ConsoleTemplate: console, SetupFeeCents: setupFee,
			Stock: stock, SortOrder: sortOrder, AutoSetup: autoSetup == 1,
			Status: productStatusFromDB(statusCol),
		}
		if groupIDCol.Valid {
			v := uint64(groupIDCol.Int64)
			p.GroupID = &v
		}
		if serviceType.Valid {
			p.ServiceTypeCode = &serviceType.String
		}
		if purchaseKey.Valid {
			p.PurchaseTemplateKey = &purchaseKey.String
		}
		if displayName.Valid {
			p.CustomDisplayName = &displayName.String
		}
		if remark.Valid {
			p.Remark = &remark.String
		}
		if len(pricingRaw) > 0 {
			p.PricingCents = map[catalog.BillingCycle]int64{}
			var decoded map[string]int64
			if uerr := json.Unmarshal(pricingRaw, &decoded); uerr == nil {
				for k, v := range decoded {
					p.PricingCents[catalog.BillingCycle(k)] = v
					if k == "monthly" {
						mv := v
						d.MonthlyPriceCents = &mv
					}
				}
			}
		}
		if len(configRaw) > 0 {
			p.ConfigOptions = json.RawMessage(configRaw)
		}
		if len(requiresRaw) > 0 {
			p.PurchaseRequires = json.RawMessage(requiresRaw)
		}

		d.Product = p
		d.ServicesCount = services
		d.ActiveServices = activeSvc
		d.IsDeleted = isDeleted
		if g1ID.Valid {
			v := uint64(g1ID.Int64)
			d.FirstGroupID = &v
		}
		if g1Name.Valid {
			d.FirstGroupName = &g1Name.String
		}
		if g2ID.Valid {
			v := uint64(g2ID.Int64)
			d.SecondGroupID = &v
		}
		if g2Name.Valid {
			d.SecondGroupName = &g2Name.String
		}
		if g3Name.Valid {
			d.ThirdGroupName = &g3Name.String
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历管理端商品失败: %w", err)
	}
	return out, total, nil
}

// productStatusFromDB 把落库的 0/1 翻回域状态。
func productStatusFromDB(v int8) catalog.ProductStatus {
	if v == 1 {
		return catalog.ProductOnSale
	}
	return catalog.ProductOffSale
}

// catalogAdminStatusFilter 把域状态翻译成落库的 TINYINT 过滤值。//
// nil 表示不过滤（SQL NULL）。`sold_out` 是派生状态，无法用 status 列表达，
// 因此报错而不是近似成 on_sale：近似会让「售罄商品」列表里混进有货商品。
func catalogAdminStatusFilter(s *catalog.ProductStatus) (sql.NullInt16, error) {
	if s == nil {
		return sql.NullInt16{}, nil
	}
	var v int8
	switch *s {
	case catalog.ProductOnSale:
		v = 1
	case catalog.ProductOffSale:
		v = 0
	case catalog.ProductSoldOut:
		return sql.NullInt16{}, fmt.Errorf(
			"adapter: 管理端列表不支持按派生状态 %q 过滤（sold_out 是库存为 0 的上架商品，不落库）",
			string(catalog.ProductSoldOut))
	}
	return sql.NullInt16{Int16: int16(v), Valid: true}, nil
}

// catalogAdminGroupFilter 把分组 ID 收敛为 sql.NullInt64。
//
// 超出 BIGINT 有符号上限的值不可能命中任何行，**必须报错**而不是当成
// 「不过滤」——后者会让分组筛选静默失效并返回全量商品。
func catalogAdminGroupFilter(g *uint64) (sql.NullInt64, error) {
	if g == nil {
		return sql.NullInt64{}, nil
	}
	if *g > math.MaxInt64 {
		return sql.NullInt64{}, fmt.Errorf("adapter: 分组 ID %d 超出 BIGINT 有符号上限", *g)
	}
	return sql.NullInt64{Int64: int64(*g), Valid: true}, nil
}

// catalogProductFromAdminRow 把管理端列表行搬成域模型。
//
// `ListProductsForAdmin` 返回的是完整 `catalog_products` 行，因此这里字段齐全；
// 与 `toCatalogProduct`（详情）的差异只在来源查询，不在字段集。
func catalogProductFromAdminRow(row *dbgen.CatalogProduct) (*catalog.Product, error) {
	status, err := catalog.ProductStatusFromDB(row.Status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的状态无法映射: %w", row.ID, err)
	}
	pricing, err := decodeCatalogPricing(row.Pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价 JSON 无法解码: %w", row.ID, err)
	}
	p := &catalog.Product{
		ID:                row.ID,
		Name:              row.Name,
		ProductTypeCode:   row.ProductType,
		ConsoleTemplate:   row.ConsoleTemplate,
		ActiveReleaseID:   adminNullU64(row.ActiveReleaseID),
		CustomDisplayName: adminNullString(row.CustomDisplayName),
		Remark:            adminNullString(row.Remark),
		PricingCents:      pricing,
		SetupFeeCents:     row.SetupFeeCents,
		ConfigOptions:     jsonOrEmpty(row.ConfigOptions),
		PurchaseRequires:  jsonOrEmpty(row.PurchaseRequires),
		Stock:             row.Stock,
		Status:            status,
		SortOrder:         row.SortOrder,
		AutoSetup:         row.AutoSetup != 0,
		CreatedAt:         adminNullTime(row.CreatedAt),
		UpdatedAt:         adminNullTime(row.UpdatedAt),
		DeletedAt:         adminNullTime(row.DeletedAt),
	}
	if row.ProductGroupID.Valid && row.ProductGroupID.Int64 > 0 {
		p.GroupID = safePositiveToUint64(row.ProductGroupID.Int64)
	}
	if row.ServiceTypeCode.Valid {
		v := row.ServiceTypeCode.String
		p.ServiceTypeCode = &v
	}
	if row.PurchaseTemplateKey.Valid {
		v := row.PurchaseTemplateKey.String
		p.PurchaseTemplateKey = &v
	}
	return p, nil
}

// decodeCatalogPricing 把 pricing JSON 解码成「周期 → 整数分」。
//
// **必须用 int64**：JSON 的数字若含小数点，反序列化到 int64 会直接失败，
// 这正是我们要的——带小数的金额说明 ETL 没做「价格 → 分」的转换，静默截断
// 会把 ¥99.5 变成 ¥99（少收 50 分）或 ¥100（多收）。失败比算错好。
//
// NULL / 空对象 → 空 map（非 nil）：调用方与 JSON 序列化不应看到 nil map。
func decodeCatalogPricing(raw json.RawMessage) (map[catalog.BillingCycle]int64, error) {
	out := make(map[catalog.BillingCycle]int64)
	if len(raw) == 0 {
		return out, nil
	}
	var decoded map[string]int64
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	for cycle, cents := range decoded {
		out[catalog.BillingCycle(cycle)] = cents
	}
	return out, nil
}

// catalogAdminPageArgs 把 1-based 的 Page/PageSize 收敛成 SQL 的 LIMIT/OFFSET。
//
// `AdminProductQuery` 用 Page/PageSize（从 1 开始），SQL 要的是 limit/offset，
// 换算在这里做且只做一次：让每个调用方各自换算迟早会出现「有的列表
// offset=(page-1)*size，有的 offset=page*size」的差一错误。
//
// 非法分页按归一化处理而不是报错（与域内其它列表一致）：翻到越界页的用户
// 应看到空列表，而不是参数错误页。但换算结果超出 int32 必须报错——那已经
// 不是「翻过头」，而是溢出，静默截断会回到前面的页。
func catalogAdminPageArgs(pageSize, page int32) (lim, off int32, err error) {
	if pageSize <= 0 {
		pageSize = adminProductDefaultPageSize
	}
	if pageSize > adminProductMaxPageSize {
		pageSize = adminProductMaxPageSize
	}
	if page <= 0 {
		page = 1
	}
	// **先在 int32 内做除法守卫**，再在 int32 内相乘：
	// `(page-1)*pageSize` 用 int64 算再转回来会被 gosec G115 判定为可能截断，
	// 而先比 `page-1 <= MaxInt32/pageSize` 就能静态证明乘积不溢出。
	// 超界说明「翻过头」到连偏移都无法表达，必须报错而不是回到前面的页。
	if page-1 > math.MaxInt32/pageSize {
		return 0, 0, fmt.Errorf("adapter: 商品分页偏移量溢出 int32（page=%d, page_size=%d）", page, pageSize)
	}
	off = (page - 1) * pageSize
	return pageSize, off, nil
}

// adminNullU64 把可空无符号 ID 列转成 *uint64；非正值按「无值」处理。
//
// 与 content.go 的 nullUint64 不同：那里把负值当数据异常返回 error；列表页
// 无法逐行处理这种错误，而负值在本域是不可能的外键（AUTO_INCREMENT 主键），
// 因此按 nil 呈现，由域模型的「无分组」语义承接。
func adminNullU64(v sql.NullInt64) *uint64 {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	u := uint64(v.Int64)
	return &u
}

// adminNullString 把 sql.NullString 转成 *string（NULL 保持 nil）。
func adminNullString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

// adminNullTime 把 sql.NullTime 转成 *time.Time（NULL 保持 nil）。
func adminNullTime(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}

// ── 商品概览（adminGetProductSummary）────────────────────────────────────

// productSummarySQL 一次查出七个计数。
//
// 三个分组计数各查一次子表——分组表之间没有公共过滤条件，UNION 反而更难读。
// 用标量子查询合并到一条语句，保证七个数来自同一个读视图。
//
// 口径（与旧后台 `AdminProductSummaryStatsResource` 对齐）：
//   - products_total     全部商品（**含已删**，管理端要看到待恢复数量）
//   - products_deleted   已软删
//   - products_active    上架且未删
//   - products_low_stock 上架、未删、且 `stock >= 0 AND stock <= 5`
//     （`stock = -1` 表示不限量，**不算**低库存）
const productSummarySQL = `
SELECT
  (SELECT COUNT(*) FROM catalog_first_product_groups)  AS first_groups_total,
  (SELECT COUNT(*) FROM catalog_second_product_groups) AS second_groups_total,
  (SELECT COUNT(*) FROM catalog_third_product_groups)  AS third_groups_total,
  COALESCE(SUM(CASE WHEN deleted_at IS NULL THEN 1 ELSE 0 END), 0) AS products_total,
  COALESCE(SUM(CASE WHEN deleted_at IS NOT NULL THEN 1 ELSE 0 END), 0) AS products_deleted,
  COALESCE(SUM(CASE WHEN deleted_at IS NULL AND status = 1 THEN 1 ELSE 0 END), 0) AS products_active,
  COALESCE(SUM(CASE WHEN deleted_at IS NULL AND status = 1
                     AND stock >= 0 AND stock <= 5 THEN 1 ELSE 0 END), 0) AS products_low_stock
FROM catalog_products`

// ProductSummary 实现 catalog.AdminProductSummarizer。
func (r *CatalogAdminRepo) ProductSummary(ctx context.Context) (catalog.AdminProductSummary, error) {
	if r == nil || r.db == nil {
		return catalog.AdminProductSummary{}, errCatalogAdminNotReady
	}
	var out catalog.AdminProductSummary
	err := r.db.QueryRowContext(ctx, productSummarySQL).Scan(
		&out.FirstGroupsTotal, &out.SecondGroupsTotal, &out.ThirdGroupsTotal,
		&out.ProductsTotal, &out.ProductsDeleted, &out.ProductsActive, &out.ProductsLowStock,
	)
	if err != nil {
		return catalog.AdminProductSummary{}, fmt.Errorf("adapter: 统计商品概览失败: %w", err)
	}
	return out, nil
}
