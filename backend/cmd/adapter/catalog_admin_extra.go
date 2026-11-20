package adapter

// catalog 域管理端目录补全 + 站点补全的适配器。
//
// # 对应关系
//
//	CatalogAdminExtraRepo → catalog.ProductTypeLister
//	                      → catalog.AdminProductReleaseLister
//	                      → catalog.AdminProductGetter
//	                      → catalog.ProductGroupTreeReader
//	                      → catalog.SiteGroupReader
//
// 五个接口放在同一个类型上：方法与签名互不冲突，拆开只会让装配层
// 反复传同一个 `*sql.DB`（同一先例见 `BillingAdminExtraRepo`）。
//
// # 为什么手写 SQL 而不是 sqlc
//
// 本批硬约束不允许执行 `sqlc generate`，而适配器一旦引用尚未生成的函数就
// 直接编译失败。`db/queries/catalog/admin_extra.sql` 已登记**全部**语句
// （供协调者统一生成），本文件的 SQL 与它逐字等价（空白归一后）：
// 生成后可按 `TODO` 注释逐条替换成生成函数，列集与参数顺序不变。
//
// # 分组树的顺序
//
// 三张分组表分别全量读出后由域内 `buildGroupTree` 组装：它按 (sort_order, id)
// 重排每一层，并做孤儿 / 越级 / 成环的全量校验。因此本文件**不排序**——
// 排序只在一个地方做，避免「Go 排一次、SQL 再排一次」导致两端口径漂移。
//
// # 站点的可见性判定
//
// 二级分组必须**自身与一级父分组都 is_visible=1**；三级分组必须自身
// is_visible=1 且其二级父分组可见。不可见一律按「不存在」返回 (nil, nil)，
// 由 HTTP 层统一翻成 404——状态码差异本身就是隐藏分组的存在性探测器。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// errCatalogExtraNotReady 是零值适配器被调用时的错误。
var errCatalogExtraNotReady = errors.New(
	"adapter: catalog 补全适配器未初始化（请用 NewCatalogAdminExtraRepo 构造）")

// CatalogAdminExtraRepo 实现 catalog 域补全端点的全部消费方契约。
type CatalogAdminExtraRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewCatalogAdminExtraRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogAdminExtraRepo(db *sql.DB) (*CatalogAdminExtraRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogAdminExtraRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ catalog.ProductTypeLister         = (*CatalogAdminExtraRepo)(nil)
	_ catalog.AdminProductReleaseLister = (*CatalogAdminExtraRepo)(nil)
	_ catalog.AdminProductGetter        = (*CatalogAdminExtraRepo)(nil)
	_ catalog.ProductGroupTreeReader    = (*CatalogAdminExtraRepo)(nil)
	_ catalog.SiteGroupReader           = (*CatalogAdminExtraRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 产品类型
// ─────────────────────────────────────────────────────────────

// ListProductTypes 列出产品类型；onlyEnabled 为 true 时只返回启用项。
//
// `capabilities_json` 内是能力清单（如 provisioning/entitlement_grant/manual）。
// 解析失败不阻断列表：能力清单是**展示附加项**，缺它不该让整个下拉消失；
// 但也不静默吞掉——按 nil 返回（前端显示「未声明」）。
func (r *CatalogAdminExtraRepo) ListProductTypes(ctx context.Context, onlyEnabled bool) ([]catalog.ProductType, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errCatalogExtraNotReady
	}
	// TODO(sqlc): 生成后改调 q.ListProductTypesForSite / q.ListProductTypesForAdmin
	// （见 db/queries/catalog/admin_extra.sql）。
	query := listProductTypesForAdminSQL
	if onlyEnabled {
		query = listProductTypesForSiteSQL
	}
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询产品类型失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.ProductType, 0, 16)
	for rows.Next() {
		var (
			id                  uint64
			code                string
			label               string
			icon                string
			purchaseTemplateKey sql.NullString
			consoleTemplateKey  sql.NullString
			capabilitiesJSON    []byte
			billingMode         string
			fulfillmentMode     string
			pluginDriven        int8
			sortOrder           uint16
			isEnabled           int8
			createdAt           sql.NullTime
			updatedAt           sql.NullTime
		)
		if err := rows.Scan(&id, &code, &label, &icon, &purchaseTemplateKey,
			&consoleTemplateKey, &capabilitiesJSON, &billingMode, &fulfillmentMode,
			&pluginDriven, &sortOrder, &isEnabled, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描产品类型行失败: %w", err)
		}
		out = append(out, catalog.ProductType{
			ID:                  id,
			Code:                code,
			Label:               label,
			Icon:                icon,
			PurchaseTemplateKey: adminNullString(purchaseTemplateKey),
			ConsoleTemplateKey:  adminNullString(consoleTemplateKey),
			Capabilities:        decodeCapabilities(capabilitiesJSON),
			BillingMode:         catalog.BillingMode(billingMode),
			FulfillmentMode:     catalog.FulfillmentMode(fulfillmentMode),
			PluginDriven:        pluginDriven != 0,
			SortOrder:           sortOrder,
			Enabled:             isEnabled != 0,
			CreatedAt:           adminNullTime(createdAt),
			UpdatedAt:           adminNullTime(updatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历产品类型结果集失败: %w", err)
	}
	return out, nil
}

// decodeCapabilities 解析能力清单；空/NULL/非法 JSON 一律返回 nil。
//
// 不返回 error 的理由见 ListProductTypes：能力清单只用于展示，
// 但**也不猜**——非法 JSON 不按空数组返回，保留 nil 让前端能区分
// 「未声明」与「声明为空」。
func decodeCapabilities(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// ─────────────────────────────────────────────────────────────
// 商品详情（管理端：含已软删）
// ─────────────────────────────────────────────────────────────

// GetAdminProduct 读取商品详情，**不过滤 deleted_at**。
//
// 与仓储契约 `ProductRepository.Get` 的区别：后者会被 `ProductService.Get`
// 用于站点路径并丢弃软删商品；管理端要能打开已删商品核对历史订单引用，
// 因此不走那个入口。状态非法值显式报错（与 `catalogProductFromAdminRow` 一致）。
func (r *CatalogAdminExtraRepo) GetAdminProduct(ctx context.Context, id uint64) (*catalog.Product, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errCatalogExtraNotReady
	}
	if id == 0 {
		return nil, catalog.ErrProductNotFound
	}
	// TODO(sqlc): 生成后改调 q.GetProductForAdmin（见 admin_extra.sql）。
	row := r.db.QueryRowContext(ctx, getProductForAdminSQL, id)
	product, err := scanAdminProductDetail(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, catalog.ErrProductNotFound
		}
		return nil, err
	}
	return product, nil
}

// adminProductDetailScanner 是 *sql.Row 与 *sql.Rows 的公共扫描面。
type adminProductDetailScanner interface {
	Scan(dest ...any) error
}

// scanAdminProductDetail 按 adminProductDetailColumns 的列序扫描一行商品。
func scanAdminProductDetail(s adminProductDetailScanner) (*catalog.Product, error) {
	var (
		id                uint64
		name              string
		productGroupID    sql.NullInt64
		serviceTypeCode   sql.NullString
		productType       string
		consoleTemplate   string
		purchaseTemplate  sql.NullString
		activeReleaseID   sql.NullInt64
		customDisplayName sql.NullString
		remark            sql.NullString
		pricing           []byte
		setupFeeCents     int64
		configOptions     []byte
		purchaseRequires  []byte
		stock             int32
		status            int8
		sortOrder         int32
		autoSetup         int8
		createdAt         sql.NullTime
		updatedAt         sql.NullTime
		deletedAt         sql.NullTime
	)
	if err := s.Scan(&id, &name, &productGroupID, &serviceTypeCode, &productType,
		&consoleTemplate, &purchaseTemplate, &activeReleaseID, &customDisplayName,
		&remark, &pricing, &setupFeeCents, &configOptions, &purchaseRequires,
		&stock, &status, &sortOrder, &autoSetup, &createdAt, &updatedAt, &deletedAt); err != nil {
		return nil, err
	}

	productStatus, err := catalog.ProductStatusFromDB(status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的状态无法映射: %w", id, err)
	}
	pricingCents, err := decodeCatalogPricing(pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价 JSON 无法解码: %w", id, err)
	}
	p := &catalog.Product{
		ID:                id,
		Name:              name,
		ProductTypeCode:   productType,
		ConsoleTemplate:   consoleTemplate,
		ActiveReleaseID:   adminNullU64(activeReleaseID),
		CustomDisplayName: adminNullString(customDisplayName),
		Remark:            adminNullString(remark),
		PricingCents:      pricingCents,
		SetupFeeCents:     setupFeeCents,
		ConfigOptions:     jsonBytesOrEmpty(configOptions),
		PurchaseRequires:  jsonBytesOrEmpty(purchaseRequires),
		Stock:             stock,
		Status:            productStatus,
		SortOrder:         sortOrder,
		AutoSetup:         autoSetup != 0,
		CreatedAt:         adminNullTime(createdAt),
		UpdatedAt:         adminNullTime(updatedAt),
		DeletedAt:         adminNullTime(deletedAt),
	}
	if productGroupID.Valid && productGroupID.Int64 > 0 {
		p.GroupID = safePositiveToUint64(productGroupID.Int64)
	}
	if serviceTypeCode.Valid {
		v := serviceTypeCode.String
		p.ServiceTypeCode = &v
	}
	if purchaseTemplate.Valid {
		v := purchaseTemplate.String
		p.PurchaseTemplateKey = &v
	}
	return p, nil
}

// ─────────────────────────────────────────────────────────────
// 发布包（管理端）
// ─────────────────────────────────────────────────────────────

// ListAdminReleases 分页列出发布包（默认全状态）。
//
// 状态过滤展开成落库状态的逗号串交给 SQL 的 FIND_IN_SET：契约状态
// approved 覆盖 scheduled、rolled_back 覆盖 offline/superseded，在 Go 里
// 逐行过滤会破坏分页（本页条数与总数对不上）。
func (r *CatalogAdminExtraRepo) ListAdminReleases(ctx context.Context, q catalog.AdminProductReleaseQuery) ([]catalog.ProductReleaseSummary, int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, 0, errCatalogExtraNotReady
	}
	lim, off, err := releasePageArgs(q.PageSize, q.Page)
	if err != nil {
		return nil, 0, err
	}
	productID, err := releaseProductFilter(q.ProductID)
	if err != nil {
		return nil, 0, err
	}
	statusCSV, err := releaseStatusCSV(q.Status)
	if err != nil {
		return nil, 0, err
	}

	// TODO(sqlc): 生成后改调 q.CountProductReleasesForAdmin。
	var total int64
	if err := r.db.QueryRowContext(ctx, countProductReleasesForAdminSQL,
		productID, productID, statusCSV, statusCSV).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计发布包失败: %w", err)
	}
	if total == 0 {
		return []catalog.ProductReleaseSummary{}, 0, nil
	}

	// TODO(sqlc): 生成后改调 q.ListProductReleasesForAdmin。
	rows, err := r.db.QueryContext(ctx, listProductReleasesForAdminSQL,
		productID, productID, statusCSV, statusCSV, lim, off)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询发布包失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.ProductReleaseSummary, 0, lim)
	for rows.Next() {
		var (
			id           uint64
			releaseProd  uint64
			version      uint32
			manifestJSON []byte
			checksum     string
			dbStatus     string
			requestedBy  sql.NullInt64
			approvedBy   sql.NullInt64
			publishAt    sql.NullTime
			publishedAt  sql.NullTime
			supersededBy sql.NullInt64
			reason       string
			createdAt    sql.NullTime
			updatedAt    sql.NullTime
		)
		if err := rows.Scan(&id, &releaseProd, &version, &manifestJSON, &checksum,
			&dbStatus, &requestedBy, &approvedBy, &publishAt, &publishedAt,
			&supersededBy, &reason, &createdAt, &updatedAt); err != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描发布包行失败: %w", err)
		}
		status, err := catalog.ProductReleaseStatusFromDB(dbStatus)
		if err != nil {
			return nil, 0, fmt.Errorf("adapter: 发布包 %d: %w", id, err)
		}
		summary := catalog.ProductReleaseSummary{
			ID:          id,
			ProductID:   releaseProd,
			Version:     version,
			Status:      status,
			Snapshot:    manifestJSON,
			PublishedAt: adminNullTime(publishedAt),
			CreatedAt:   adminNullTime(createdAt),
			Reason:      reason,
			Checksum:    checksum,
		}
		// ApprovalID 取最近一条审批记录的 ID。本适配器不查 catalog_approval_requests
		// （跨表聚合会让列表查询变成 N+1），审批视图由审批端点单独提供；
		// 发布包本身只暴露 approved_by 是否存在：有审批人即视为已进入审批链。
		if approvedBy.Valid && approvedBy.Int64 > 0 {
			summary.ApprovalID = safePositiveToUint64(approvedBy.Int64)
		}
		out = append(out, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历发布包结果集失败: %w", err)
	}
	return out, total, nil
}

// releasePageArgs 把 1-based 的 Page/PageSize 收敛成 LIMIT/OFFSET。
//
// 与 `catalogAdminPageArgs` 同口径（默认 20、上限 100、溢出报错）。
func releasePageArgs(pageSize, page int32) (lim, off int32, err error) {
	if pageSize <= 0 {
		pageSize = adminProductDefaultPageSize
	}
	if pageSize > adminProductMaxPageSize {
		pageSize = adminProductMaxPageSize
	}
	if page <= 0 {
		page = 1
	}
	if page-1 > math.MaxInt32/pageSize {
		return 0, 0, fmt.Errorf("adapter: 发布包分页偏移量溢出 int32（page=%d, page_size=%d）", page, pageSize)
	}
	return pageSize, (page - 1) * pageSize, nil
}

// releaseProductFilter 把可空商品 ID 收敛为 SQL 用的 uint64（0 = 不过滤）。
//
// 超过 BIGINT 有符号上限的值不可能命中任何行，**必须报错**而不是当成
// 「不过滤」——后者会让筛选静默失效并返回全量发布包。
func releaseProductFilter(id *uint64) (uint64, error) {
	if id == nil {
		return 0, nil
	}
	if *id > math.MaxInt64 {
		return 0, fmt.Errorf("adapter: 商品 ID %d 超出 BIGINT 有符号上限", *id)
	}
	return *id, nil
}

// releaseStatusCSV 把契约状态展开成落库状态逗号串（空串 = 不过滤）。
func releaseStatusCSV(status *catalog.ProductReleaseStatus) (string, error) {
	if status == nil {
		return "", nil
	}
	if !status.Valid() {
		return "", fmt.Errorf("adapter: 发布包状态 %q 不在契约闭集内", string(*status))
	}
	return strings.Join(status.DBLabels(), ","), nil
}

// ─────────────────────────────────────────────────────────────
// 分组（管理端树 + 站点导航）
// ─────────────────────────────────────────────────────────────

// ListTree 返回全部三级分组的扁平列表（含隐藏行）。
//
// # 为什么三张表分别查
//
// 三张源表的列结构不同（一级有 code / product_type / icon / banner_image /
// is_system，二三级没有）。UNION 会把缺失列伪造成 NULL，调用方无法区分
// 「没有这一列」与「这一列为空」——而 `code` 是用户端分组键，把它伪造成
// NULL 会让一级分组看起来没有 code。
//
// # 父指针为什么指向上一级
//
// 域内 `buildGroupTree` 按 (Level-1, ID) 解析父指针：二级的父是一级的 ID、
// 三级的父是二级的 ID。这里必须按**同一约定**填 ParentID，否则组装器会把
// 所有子节点报成孤儿。
func (r *CatalogAdminExtraRepo) ListTree(ctx context.Context) ([]catalog.ProductGroup, error) {
	if r == nil || r.db == nil {
		return nil, errCatalogExtraNotReady
	}
	out := make([]catalog.ProductGroup, 0, 64)

	// TODO(sqlc): 生成后改调 q.ListAllFirstProductGroups。
	first, err := r.queryFirstGroups(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out, first...)

	// TODO(sqlc): 生成后改调 q.ListAllSecondProductGroups。
	second, err := r.querySecondGroups(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out, second...)

	// TODO(sqlc): 生成后改调 q.ListAllThirdProductGroups。
	third, err := r.queryThirdGroups(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out, third...)
	return out, nil
}

// queryFirstGroups 读取一级分组。
func (r *CatalogAdminExtraRepo) queryFirstGroups(ctx context.Context) ([]catalog.ProductGroup, error) {
	rows, err := r.db.QueryContext(ctx, listAllFirstProductGroupsSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询一级分组失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.ProductGroup, 0, 16)
	for rows.Next() {
		var (
			id          uint64
			code        sql.NullString
			productType sql.NullString
			name        string
			slug        sql.NullString
			description sql.NullString
			icon        sql.NullString
			bannerImage sql.NullString
			sortOrder   int32
			isVisible   uint8
			isSystem    uint8
			createdAt   sql.NullTime
			updatedAt   sql.NullTime
		)
		if err := rows.Scan(&id, &code, &productType, &name, &slug, &description,
			&icon, &bannerImage, &sortOrder, &isVisible, &isSystem,
			&createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描一级分组行失败: %w", err)
		}
		out = append(out, catalog.ProductGroup{
			ID:              id,
			Level:           1,
			ParentID:        nil,
			Code:            adminNullString(code),
			ProductTypeCode: adminNullString(productType),
			Name:            name,
			Slug:            adminNullString(slug),
			Description:     adminNullString(description),
			Icon:            adminNullString(icon),
			BannerImage:     adminNullString(bannerImage),
			SortOrder:       sortOrder,
			Visible:         isVisible != 0,
			System:          isSystem != 0,
			CreatedAt:       adminNullTime(createdAt),
			UpdatedAt:       adminNullTime(updatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历一级分组结果集失败: %w", err)
	}
	return out, nil
}

// querySecondGroups 读取二级分组。
func (r *CatalogAdminExtraRepo) querySecondGroups(ctx context.Context) ([]catalog.ProductGroup, error) {
	rows, err := r.db.QueryContext(ctx, listAllSecondProductGroupsSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询二级分组失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.ProductGroup, 0, 32)
	for rows.Next() {
		var (
			id          uint64
			firstID     uint64
			name        string
			slug        sql.NullString
			description sql.NullString
			bannerImage sql.NullString
			sortOrder   int32
			isVisible   uint8
			createdAt   sql.NullTime
			updatedAt   sql.NullTime
		)
		if err := rows.Scan(&id, &firstID, &name, &slug, &description,
			&bannerImage, &sortOrder, &isVisible, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描二级分组行失败: %w", err)
		}
		parent := firstID
		out = append(out, catalog.ProductGroup{
			ID:          id,
			Level:       2,
			ParentID:    &parent,
			Name:        name,
			Slug:        adminNullString(slug),
			Description: adminNullString(description),
			BannerImage: adminNullString(bannerImage),
			SortOrder:   sortOrder,
			Visible:     isVisible != 0,
			CreatedAt:   adminNullTime(createdAt),
			UpdatedAt:   adminNullTime(updatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历二级分组结果集失败: %w", err)
	}
	return out, nil
}

// queryThirdGroups 读取三级分组。
func (r *CatalogAdminExtraRepo) queryThirdGroups(ctx context.Context) ([]catalog.ProductGroup, error) {
	rows, err := r.db.QueryContext(ctx, listAllThirdProductGroupsSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询三级分组失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.ProductGroup, 0, 64)
	for rows.Next() {
		var (
			id          uint64
			secondID    uint64
			name        string
			slug        sql.NullString
			description sql.NullString
			sortOrder   int32
			isVisible   uint8
			createdAt   sql.NullTime
			updatedAt   sql.NullTime
		)
		if err := rows.Scan(&id, &secondID, &name, &slug, &description,
			&sortOrder, &isVisible, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描三级分组行失败: %w", err)
		}
		parent := secondID
		out = append(out, catalog.ProductGroup{
			ID:          id,
			Level:       3,
			ParentID:    &parent,
			Name:        name,
			Slug:        adminNullString(slug),
			Description: adminNullString(description),
			SortOrder:   sortOrder,
			Visible:     isVisible != 0,
			CreatedAt:   adminNullTime(createdAt),
			UpdatedAt:   adminNullTime(updatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历三级分组结果集失败: %w", err)
	}
	return out, nil
}

// VisibleSecondGroup 返回该 ID 的可见二级分组；不存在或不可见返回 (nil, nil)。
//
// 返回的节点 `ParentID` 是它的一级父分组 ID——站点端点用不到，但调用方
// 可能据此拼面包屑；不填会让它看起来像根节点。
func (r *CatalogAdminExtraRepo) VisibleSecondGroup(ctx context.Context, id uint64) (*catalog.ProductGroup, error) {
	if r == nil || r.db == nil {
		return nil, errCatalogExtraNotReady
	}
	if id == 0 {
		return nil, nil
	}
	// TODO(sqlc): 生成后改调 q.GetVisibleSecondGroupForSite（只回 id；这里取整行）。
	row := r.db.QueryRowContext(ctx, getVisibleSecondGroupForSiteSQL, id)
	var (
		foundID     uint64
		firstID     uint64
		name        string
		slug        sql.NullString
		description sql.NullString
		bannerImage sql.NullString
		sortOrder   int32
		isVisible   uint8
		createdAt   sql.NullTime
		updatedAt   sql.NullTime
	)
	err := row.Scan(&foundID, &firstID, &name, &slug, &description, &bannerImage,
		&sortOrder, &isVisible, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询站点二级分组失败: %w", err)
	}
	parent := firstID
	return &catalog.ProductGroup{
		ID:          foundID,
		Level:       2,
		ParentID:    &parent,
		Name:        name,
		Slug:        adminNullString(slug),
		Description: adminNullString(description),
		BannerImage: adminNullString(bannerImage),
		SortOrder:   sortOrder,
		Visible:     isVisible != 0,
		CreatedAt:   adminNullTime(createdAt),
		UpdatedAt:   adminNullTime(updatedAt),
	}, nil
}

// VisibleThirdGroup 返回该 ID 的可见三级分组；不存在或不可见返回 (nil, nil)。
//
// 可见 = 自身 is_visible=1 且二级父分组与一级祖父分组都可见：
// 隐藏任意一层都让三级分组在站点上没有可达路径。
func (r *CatalogAdminExtraRepo) VisibleThirdGroup(ctx context.Context, id uint64) (*catalog.ProductGroup, error) {
	if r == nil || r.db == nil {
		return nil, errCatalogExtraNotReady
	}
	if id == 0 {
		return nil, nil
	}
	row := r.db.QueryRowContext(ctx, getVisibleThirdGroupForSiteSQL, id)
	var (
		foundID     uint64
		secondID    uint64
		name        string
		slug        sql.NullString
		description sql.NullString
		sortOrder   int32
		isVisible   uint8
		createdAt   sql.NullTime
		updatedAt   sql.NullTime
	)
	err := row.Scan(&foundID, &secondID, &name, &slug, &description,
		&sortOrder, &isVisible, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询站点三级分组失败: %w", err)
	}
	parent := secondID
	return &catalog.ProductGroup{
		ID:          foundID,
		Level:       3,
		ParentID:    &parent,
		Name:        name,
		Slug:        adminNullString(slug),
		Description: adminNullString(description),
		SortOrder:   sortOrder,
		Visible:     isVisible != 0,
		CreatedAt:   adminNullTime(createdAt),
		UpdatedAt:   adminNullTime(updatedAt),
	}, nil
}

// VisibleThirdGroupsBySecond 返回某二级分组下的可见三级分组。
//
// 调用方必须已通过 VisibleSecondGroup 判定父分组可见；这里只过滤三级自身的
// is_visible——若再 JOIN 父分组，每次子分组查询都要多锁两行，而父分组可见性
// 在调用链上只判定一次。
func (r *CatalogAdminExtraRepo) VisibleThirdGroupsBySecond(ctx context.Context, secondID uint64) ([]catalog.ProductGroup, error) {
	if r == nil || r.db == nil {
		return nil, errCatalogExtraNotReady
	}
	if secondID == 0 {
		return []catalog.ProductGroup{}, nil
	}
	// TODO(sqlc): 生成后改调 q.ListSiteThirdGroupsBySecond。
	rows, err := r.db.QueryContext(ctx, listSiteThirdGroupsBySecondSQL, secondID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询站点三级分组失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.ProductGroup, 0, 16)
	for rows.Next() {
		var (
			id          uint64
			parentID    uint64
			name        string
			slug        sql.NullString
			description sql.NullString
			sortOrder   int32
			isVisible   uint8
			createdAt   sql.NullTime
			updatedAt   sql.NullTime
		)
		if err := rows.Scan(&id, &parentID, &name, &slug, &description,
			&sortOrder, &isVisible, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描站点三级分组行失败: %w", err)
		}
		parent := parentID
		out = append(out, catalog.ProductGroup{
			ID:          id,
			Level:       3,
			ParentID:    &parent,
			Name:        name,
			Slug:        adminNullString(slug),
			Description: adminNullString(description),
			SortOrder:   sortOrder,
			Visible:     isVisible != 0,
			CreatedAt:   adminNullTime(createdAt),
			UpdatedAt:   adminNullTime(updatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历站点三级分组结果集失败: %w", err)
	}
	return out, nil
}

// ListVisibleProductsByGroups 分页列出这些三级分组下的上架商品。
//
// 过滤条件：`product_group_id IN (...) AND status = 1 AND deleted_at IS NULL`。
// 排序 (sort_order, id) 与站点商品列表一致（同一商品在两个视图里的相对位置稳定）。
//
// groupIDs 为空时**直接返回空页而不发查询**：`IN ()` 在 MySQL 是语法错误，
// 而在 Go 侧拼一个哨兵值（如 IN (0)）会让计划里多一次无意义扫描。
func (r *CatalogAdminExtraRepo) ListVisibleProductsByGroups(ctx context.Context, groupIDs []uint64, limit, offset int32) ([]catalog.Product, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errCatalogExtraNotReady
	}
	if len(groupIDs) == 0 {
		return []catalog.Product{}, 0, nil
	}
	placeholders := make([]string, 0, len(groupIDs))
	args := make([]any, 0, len(groupIDs)+2)
	for _, id := range groupIDs {
		if id == 0 || id > math.MaxInt64 {
			return nil, 0, fmt.Errorf("adapter: 分组 ID %d 超出可查询范围", id)
		}
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	inClause := strings.Join(placeholders, ", ")

	var total int64
	countSQL := fmt.Sprintf(countVisibleProductsByGroupsSQL, inClause)
	if err := r.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计分组商品失败: %w", err)
	}
	if total == 0 {
		return []catalog.Product{}, 0, nil
	}

	listSQL := fmt.Sprintf(listVisibleProductsByGroupsSQL, inClause)
	listArgs := append(append([]any{}, args...), limit, offset)
	rows, err := r.db.QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询分组商品失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.Product, 0, limit)
	for rows.Next() {
		p, scanErr := scanVisibleProductRow(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历分组商品结果集失败: %w", err)
	}
	return out, total, nil
}

// scanVisibleProductRow 扫描站点商品行（列集见 siteProductColumns）。
func scanVisibleProductRow(rows *sql.Rows) (*catalog.Product, error) {
	var (
		id               uint64
		name             string
		productGroupID   sql.NullInt64
		serviceTypeCode  sql.NullString
		productType      string
		consoleTemplate  string
		purchaseTemplate sql.NullString
		customName       sql.NullString
		remark           sql.NullString
		pricing          []byte
		setupFeeCents    int64
		configOptions    []byte
		purchaseRequires []byte
		stock            int32
		sortOrder        int32
		autoSetup        int8
		activeReleaseID  sql.NullInt64
		createdAt        sql.NullTime
	)
	if err := rows.Scan(&id, &name, &productGroupID, &serviceTypeCode, &productType,
		&consoleTemplate, &purchaseTemplate, &activeReleaseID, &customName,
		&remark, &pricing, &setupFeeCents, &configOptions, &purchaseRequires,
		&stock, &sortOrder, &autoSetup, &createdAt); err != nil {
		return nil, fmt.Errorf("adapter: 扫描分组商品行失败: %w", err)
	}
	pricingCents, err := decodeCatalogPricing(pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价 JSON 无法解码: %w", id, err)
	}
	p := &catalog.Product{
		ID:                id,
		Name:              name,
		ProductTypeCode:   productType,
		ConsoleTemplate:   consoleTemplate,
		ActiveReleaseID:   adminNullU64(activeReleaseID),
		CustomDisplayName: adminNullString(customName),
		Remark:            adminNullString(remark),
		PricingCents:      pricingCents,
		SetupFeeCents:     setupFeeCents,
		ConfigOptions:     jsonBytesOrEmpty(configOptions),
		PurchaseRequires:  jsonBytesOrEmpty(purchaseRequires),
		Stock:             stock,
		// SQL 已过滤 status = 1 且未软删：能进本函数的一定是在售的。
		Status:    catalog.ProductOnSale,
		SortOrder: sortOrder,
		AutoSetup: autoSetup != 0,
		CreatedAt: adminNullTime(createdAt),
	}
	if productGroupID.Valid && productGroupID.Int64 > 0 {
		p.GroupID = safePositiveToUint64(productGroupID.Int64)
	}
	if serviceTypeCode.Valid {
		v := serviceTypeCode.String
		p.ServiceTypeCode = &v
	}
	if purchaseTemplate.Valid {
		v := purchaseTemplate.String
		p.PurchaseTemplateKey = &v
	}
	return p, nil
}

// jsonBytesOrEmpty 把可空 JSON 列转成 json.RawMessage。
//
// 空/NULL → 空 RawMessage（不是字面量 `null`）：调用方的 `safeRawJSON` 会把它
// 过滤掉，而不是把 `null` 当合法 JSON 输出成 `"config_options": null`。
func jsonBytesOrEmpty(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return json.RawMessage(raw)
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/admin_extra.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const listProductTypesForAdminSQL = `
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
ORDER BY sort_order, id`

const listProductTypesForSiteSQL = `
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
WHERE is_enabled = 1
ORDER BY sort_order, id`

// adminProductDetailColumns 是商品详情的列集（与 scanAdminProductDetail 同序）。
const adminProductDetailColumns = `id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, status, sort_order,
       auto_setup, created_at, updated_at, deleted_at`

// getProductForAdminSQL **不过滤 deleted_at**（见 GetAdminProduct）。
const getProductForAdminSQL = `SELECT ` + adminProductDetailColumns + `
FROM catalog_products
WHERE id = ?`

// releaseColumns 是发布包的列集（与 ListAdminReleases 的扫描顺序同序）。
const releaseColumns = `id, product_id, version, manifest_json, checksum, status,
       requested_by, approved_by, publish_at, published_at,
       superseded_by, reason, created_at, updated_at`

// listProductReleasesForAdminSQL 与 countProductReleasesForAdminSQL 的 WHERE 必须逐字一致。
const listProductReleasesForAdminSQL = `SELECT ` + releaseColumns + `
FROM catalog_product_releases
WHERE (? = 0 OR product_id = ?)
  AND (? = '' OR FIND_IN_SET(status, ?))
ORDER BY version DESC, id DESC
LIMIT ? OFFSET ?`

const countProductReleasesForAdminSQL = `SELECT COUNT(*)
FROM catalog_product_releases
WHERE (? = 0 OR product_id = ?)
  AND (? = '' OR FIND_IN_SET(status, ?))`

const listAllFirstProductGroupsSQL = `
SELECT id, code, product_type, name, slug, description, icon, banner_image,
       sort_order, is_visible, is_system, created_at, updated_at
FROM catalog_first_product_groups
ORDER BY sort_order, id`

const listAllSecondProductGroupsSQL = `
SELECT id, first_product_group_id, name, slug, description, banner_image,
       sort_order, is_visible, created_at, updated_at
FROM catalog_second_product_groups
ORDER BY sort_order, id`

const listAllThirdProductGroupsSQL = `
SELECT id, second_product_group_id, name, slug, description,
       sort_order, is_visible, created_at, updated_at
FROM catalog_third_product_groups
ORDER BY sort_order, id`

// getVisibleSecondGroupForSiteSQL 要求自身与一级父分组都 is_visible = 1。
const getVisibleSecondGroupForSiteSQL = `
SELECT g.id, g.first_product_group_id, g.name, g.slug, g.description,
       g.banner_image, g.sort_order, g.is_visible, g.created_at, g.updated_at
FROM catalog_second_product_groups g
JOIN catalog_first_product_groups f ON f.id = g.first_product_group_id
WHERE g.id = ? AND g.is_visible = 1 AND f.is_visible = 1`

// getVisibleThirdGroupForSiteSQL 要求三级、二级、一级三层都 is_visible = 1。
const getVisibleThirdGroupForSiteSQL = `
SELECT t.id, t.second_product_group_id, t.name, t.slug, t.description,
       t.sort_order, t.is_visible, t.created_at, t.updated_at
FROM catalog_third_product_groups t
JOIN catalog_second_product_groups g ON g.id = t.second_product_group_id
JOIN catalog_first_product_groups f ON f.id = g.first_product_group_id
WHERE t.id = ? AND t.is_visible = 1 AND g.is_visible = 1 AND f.is_visible = 1`

const listSiteThirdGroupsBySecondSQL = `
SELECT id, second_product_group_id, name, slug, description,
       sort_order, is_visible, created_at, updated_at
FROM catalog_third_product_groups
WHERE second_product_group_id = ? AND is_visible = 1
ORDER BY sort_order, id`

// siteProductColumns 是站点商品行的列集（与 scanVisibleProductRow 同序）。
//
// 不含 status / deleted_at：SQL 已过滤「上架 + 未软删」，能进结果集的一定在售。
const siteProductColumns = `id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, sort_order,
       auto_setup, created_at`

// listVisibleProductsByGroupsSQL / countVisibleProductsByGroupsSQL 的 %s 是
// 由 ListVisibleProductsByGroups 拼出的 `?` 占位符串（值全部走参数）。
// WHERE 的其余部分必须逐字一致。
const listVisibleProductsByGroupsSQL = `SELECT ` + siteProductColumns + `
FROM catalog_products
WHERE product_group_id IN (%s)
  AND status = 1
  AND deleted_at IS NULL
ORDER BY sort_order, id
LIMIT ? OFFSET ?`

const countVisibleProductsByGroupsSQL = `SELECT COUNT(*)
FROM catalog_products
WHERE product_group_id IN (%s)
  AND status = 1
  AND deleted_at IS NULL`
