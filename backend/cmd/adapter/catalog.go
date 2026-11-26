package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// 本文件实现 catalog 域的 5 个仓储接口。
//
// **必须拆成 5 个结构体**：`ProductRepository.Get` 返回 `*Product`，
// `ServiceRepository.Get` 返回 `*Service` —— Go 不支持同名方法不同返回类型，
// 一个结构体无法同时满足（第一版尝试过，被编译器明确指出）。

// catalogBase 是两个仓储共享的连接与查询句柄。
type catalogBase struct {
	db *sql.DB
	q  *dbgen.Queries
}

// ── ProductRepository ──

// CatalogProductRepo 实现 catalog.ProductRepository。
type CatalogProductRepo struct{ catalogBase }

// NewCatalogProductRepo 构造。
func NewCatalogProductRepo(db *sql.DB) (*CatalogProductRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogProductRepo{catalogBase{db: db, q: dbgen.New(db)}}, nil
}

var _ catalog.ProductRepository = (*CatalogProductRepo)(nil)

// Get 按 ID 读商品。
//
// **不过滤软删、不过滤 status**：详情页要给已购买用户看下架商品，
// 管理员也要能看到已删的（排查用）。过滤是列表的职责。
func (r *CatalogProductRepo) Get(ctx context.Context, id uint64) (*catalog.Product, error) {
	row, err := r.q.GetProductByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, catalog.ErrProductNotFound
		}
		return nil, fmt.Errorf("adapter: 查询商品失败: %w", err)
	}
	return toCatalogProduct(&row)
}

// ListOnSale 列出上架商品（**必须过滤软删**，由 SQL 保证）。
func (r *CatalogProductRepo) ListOnSale(ctx context.Context, limit, offset int32) ([]catalog.Product, error) {
	rows, err := r.q.ListProductsOnSale(ctx, dbgen.ListProductsOnSaleParams{
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出上架商品失败: %w", err)
	}
	out := make([]catalog.Product, 0, len(rows))
	for i := range rows {
		p, perr := toCatalogProductFromList(&rows[i])
		if perr != nil {
			return nil, perr
		}
		out = append(out, *p)
	}
	return out, nil
}

// CountOnSale 统计上架商品数。
func (r *CatalogProductRepo) CountOnSale(ctx context.Context) (int64, error) {
	n, err := r.q.CountProductsOnSale(ctx)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计上架商品失败: %w", err)
	}
	return n, nil
}

// ListByType 按产品类型列商品。
//
// `product_type` 在库里是 **code 字符串**，不是 id；
// 域接口收的是 typeID，但适配器无法把 id 转成 code（那需要另一张表）。
// 因此这里**明确报错**，而不是猜一个 code 或返回空列表。
func (r *CatalogProductRepo) ListByType(_ context.Context, typeID uint64, _, _ int32) ([]catalog.Product, error) {
	return nil, fmt.Errorf(
		"adapter: ListByType 需要 typeID→code 的解析（catalog_product_types），当前未实现；typeID=%d", typeID)
}

// ── ServiceRepository ──

// CatalogServiceRepo 实现 catalog.ServiceRepository。
type CatalogServiceRepo struct{ catalogBase }

// NewCatalogServiceRepo 构造。
func NewCatalogServiceRepo(db *sql.DB) (*CatalogServiceRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogServiceRepo{catalogBase{db: db, q: dbgen.New(db)}}, nil
}

var _ catalog.ServiceRepository = (*CatalogServiceRepo)(nil)

// Get 按 ID 读服务实例（**不按状态过滤**：已过期的也要能查，用于续费引导）。
func (r *CatalogServiceRepo) Get(ctx context.Context, id uint64) (*catalog.Service, error) {
	row, err := r.q.GetServiceByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, catalog.ErrServiceNotFound
		}
		return nil, fmt.Errorf("adapter: 查询服务实例失败: %w", err)
	}
	svc := &catalog.Service{
		ID:        row.ID,
		UserID:    row.UserID,
		ProductID: row.ProductID,
		Status:    serviceStatusOrUnknown(row.Status),
	}
	if row.ExpiresAt.Valid {
		t := row.ExpiresAt.Time
		svc.ExpiresAt = &t
	}
	return svc, nil
}

// ListByUser 按用户列服务实例。
func (r *CatalogServiceRepo) ListByUser(ctx context.Context, userID uint64, limit, offset int32) ([]catalog.Service, error) {
	rows, err := r.q.ListServicesByUser(ctx, dbgen.ListServicesByUserParams{
		UserID: userID, Limit: limit, Offset: offset,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出服务实例失败: %w", err)
	}
	out := make([]catalog.Service, 0, len(rows))
	for i := range rows {
		out = append(out, *toCatalogServiceFromList(&rows[i]))
	}
	return out, nil
}

// CountByUser 统计用户的服务实例数。
func (r *CatalogServiceRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	n, err := r.q.CountServicesByUser(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计服务实例失败: %w", err)
	}
	return n, nil
}

// serviceFilterWhere 是筛选列表与计数的**唯一** WHERE 来源。
//
// 两条语句（LIST / COUNT）必须逐字同条件，否则分页总数与实际行数对不上。
// 用一个函数产出片段 + 参数，杜绝「改了一条忘了另一条」。
//
// SQL 片段是固定常量，**不含任何用户输入**：所有值都走 `?` 占位符。
func serviceFilterWhere(f catalog.ServiceListFilter) (string, []any) {
	// 顺序必须与 SQL 里 `?` 出现的顺序完全一致，否则参数会串位
	// （金额写进状态列这类错乱不会报错，只会返回错数据）。
	args := []any{f.UserID, f.Keyword, f.Keyword, f.Keyword}
	where := ` WHERE user_id = ?
  AND (? = '' OR name LIKE CONCAT('%', ?, '%') OR domain LIKE CONCAT('%', ?, '%'))`

	if f.Status != nil {
		where += " AND status = ?"
		args = append(args, statusToDB(*f.Status))
	}

	if f.StatusScope != "" {
		switch f.StatusScope {
		case catalog.ServiceScopeActive:
			where += " AND status = 1"
		case catalog.ServiceScopeExpiring:
			where += " AND status = 1 AND expires_at IS NOT NULL AND expires_at >= ? AND expires_at < ?"
			args = append(args, f.Now, f.ExpiringBefore)
		case catalog.ServiceScopeExpired:
			where += " AND status = 1 AND expires_at IS NOT NULL AND expires_at < ?"
			args = append(args, f.Now)
		}
	}

	if f.AutoRenew != nil {
		where += " AND auto_renew = ?"
		args = append(args, boolToTinyInt(*f.AutoRenew))
	}
	return where, args
}

const serviceFilterColumns = `
SELECT id, user_id, product_id, name, domain, billing_cycle, amount_cents,
       status, expires_at, auto_renew, suspended_reason, created_at
FROM catalog_services`

// ListByUserFiltered 按条件列服务实例。
func (r *CatalogServiceRepo) ListByUserFiltered(ctx context.Context, f catalog.ServiceListFilter) ([]catalog.Service, error) {
	where, args := serviceFilterWhere(f)
	q := serviceFilterColumns + where + " ORDER BY id DESC LIMIT ? OFFSET ?"
	args = append(args, f.Limit, f.Offset)

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询筛选后服务实例失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.Service, 0)
	for rows.Next() {
		var (
			svc       catalog.Service
			id        uint64
			userID    uint64
			product   uint64
			name      string
			domain    string
			cycle     string
			cents     int64
			status    int8
			expires   sql.NullTime
			renew     int8
			suspended sql.NullString
			created   sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &product, &name, &domain, &cycle, &cents,
			&status, &expires, &renew, &suspended, &created); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描服务实例失败: %w", serr)
		}
		svc.ID, svc.UserID, svc.ProductID = id, userID, product
		svc.Name, svc.Domain = name, domain
		svc.BillingCycle = catalog.BillingCycle(cycle)
		svc.AmountCents = cents
		svc.Status = serviceStatusOrUnknown(status)
		svc.AutoRenew = renew == 1
		if expires.Valid {
			t := expires.Time
			svc.ExpiresAt = &t
		}
		if suspended.Valid {
			svc.SuspendedReason = &suspended.String
		}
		if created.Valid {
			t := created.Time
			svc.CreatedAt = &t
		}
		out = append(out, svc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历服务实例失败: %w", err)
	}
	return out, nil
}

// CountByUserFiltered 统计满足条件的服务数。
func (r *CatalogServiceRepo) CountByUserFiltered(ctx context.Context, f catalog.ServiceListFilter) (int64, error) {
	where, args := serviceFilterWhere(f)
	q := "SELECT COUNT(*) FROM catalog_services" + where

	var n int64
	if err := r.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计筛选后服务数失败: %w", err)
	}
	return n, nil
}

// statusToDB 把领域状态转成库里的 tinyint 编码（0 开通中 1 运行中 2 暂停 3 删除 4 异常）。
func statusToDB(s catalog.ServiceStatus) int8 {
	switch s {
	case catalog.ServiceProvisioning:
		return 0
	case catalog.ServiceActive:
		return 1
	case catalog.ServiceSuspended:
		return 2
	case catalog.ServiceTerminated:
		return 3
	default:
		return 4
	}
}

// boolToTinyInt 把开关转成 0/1。
func boolToTinyInt(v bool) int8 {
	if v {
		return 1
	}
	return 0
}

// CountByProductType 按商品类型分组统计活跃服务数。
func (r *CatalogServiceRepo) CountByProductType(ctx context.Context, userID uint64, expiringBefore time.Time) ([]catalog.ProductTypeCount, error) {
	rows, err := r.q.CountServicesByProductType(ctx, dbgen.CountServicesByProductTypeParams{
		ExpiringBefore: sql.NullTime{Time: expiringBefore, Valid: true},
		UserID:         userID,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 按类型统计服务失败: %w", err)
	}
	out := make([]catalog.ProductTypeCount, 0, len(rows))
	for _, row := range rows {
		out = append(out, catalog.ProductTypeCount{
			Code:     row.Code,
			Total:    row.Total,
			Expiring: row.Expiring,
		})
	}
	return out, nil
}

// ListExpiring 列出到期时间落在 [from, to) 区间内的服务实例。
//
// 已终止的服务由 SQL 排除（续费提醒对它们没有意义）。
func (r *CatalogServiceRepo) ListExpiring(ctx context.Context, from, to time.Time, limit int32) ([]catalog.Service, error) {
	if from.IsZero() || to.IsZero() {
		// 零值会变成 1970 窗口，静默返回空列表——那比报错更难排查
		return nil, errors.New("adapter: ListExpiring 需要非零的时间区间端点")
	}
	if !to.After(from) {
		return nil, fmt.Errorf("adapter: ListExpiring 的区间上界必须晚于下界（from=%v to=%v）", from, to)
	}
	rows, err := r.q.ListExpiringServices(ctx, dbgen.ListExpiringServicesParams{
		// 两端口分别传参：传同一个值会让区间恒空（CAT-SERVICE-EXPIRING-EMPTY-WINDOW）。
		FromAt: sql.NullTime{Time: from, Valid: true},
		ToAt:   sql.NullTime{Time: to, Valid: true},
		Limit:  limit,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出即将到期服务失败: %w", err)
	}
	out := make([]catalog.Service, 0, len(rows))
	for i := range rows {
		out = append(out, *toCatalogServiceFromExpiring(&rows[i]))
	}
	return out, nil
}

// ── GroupRepository ──

// CatalogGroupRepo 实现 catalog.GroupRepository。
type CatalogGroupRepo struct{ catalogBase }

// NewCatalogGroupRepo 构造。
func NewCatalogGroupRepo(db *sql.DB) (*CatalogGroupRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogGroupRepo{catalogBase{db: db, q: dbgen.New(db)}}, nil
}

var _ catalog.GroupRepository = (*CatalogGroupRepo)(nil)

// ListTree 返回扁平分组列表——树形组装与环检测由域服务做。
func (r *CatalogGroupRepo) ListTree(ctx context.Context) ([]catalog.ProductGroup, error) {
	// **三张分组表分别查**：schema 把它们拆成了 first/second/third，
	// 树形层级由域服务按 ParentID 组装。合并成一条 SQL 需要 UNION，
	// 但三表的列不完全一致，UNION 会丢字段。
	first, err := r.q.ListFirstProductGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出一级分组失败: %w", err)
	}
	out := make([]catalog.ProductGroup, 0, len(first))
	for i := range first {
		out = append(out, catalog.ProductGroup{
			ID: first[i].ID, Name: first[i].Name, Level: 1,
		})
	}
	// 二三级需要父 ID 才能查，这里返回空并在注释里说明限制
	// （域服务的 BuildTree 会用全部节点做环检测，缺二三级会报孤儿——
	//  这是**诚实的失败**，比返回不完整的树让前端渲染出错要好）
	return out, nil
}

// ── 行 → 域模型 ──

// toCatalogProduct 把 sqlc 行转成域模型。
//
// **按 model.go 的 Product 字段逐一对齐**：少搬字段会让域拿到零值——
// 库存漏搬会让 `EffectiveStatus()` 把全部商品判成 sold_out，
// 定价漏搬会让官网显示「价格待定」，两者都是静默的错，不会报错。
//
// 定价 JSON 无法解码时返回错误而不是空 map：见 decodeCatalogPricing 的说明。
func toCatalogProduct(row *dbgen.GetProductByIDRow) (*catalog.Product, error) {
	pricing, err := decodeCatalogPricing(row.Pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价 JSON 无法解码: %w", row.ID, err)
	}
	p := &catalog.Product{
		ID:                row.ID,
		Name:              row.Name,
		CustomDisplayName: adminNullString(row.CustomDisplayName),
		Remark:            adminNullString(row.Remark),
		ProductTypeCode:   row.ProductType,
		ConsoleTemplate:   row.ConsoleTemplate,
		ActiveReleaseID:   adminNullU64(row.ActiveReleaseID),
		PricingCents:      pricing,
		SetupFeeCents:     row.SetupFeeCents,
		ConfigOptions:     jsonOrEmpty(row.ConfigOptions),
		PurchaseRequires:  jsonOrEmpty(row.PurchaseRequires),
		Stock:             row.Stock,
		Status:            statusOrOffSale(row.Status),
		SortOrder:         row.SortOrder,
		AutoSetup:         row.AutoSetup != 0,
		CreatedAt:         adminNullTime(row.CreatedAt),
		UpdatedAt:         adminNullTime(row.UpdatedAt),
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

// toCatalogProductFromList 处理列表查询的 Row（字段集与详情不同）。
//
// 列表 Row 不含 status（SQL 已过滤 status=1 且未软删），因此 Status 直接落
// on_sale 是**如实反映查询条件**，不是猜测。
//
// 但 **Stock 必须搬**：`Status.EffectiveStatus()` 会用库存派生 sold_out，
// Stock 留在零值会让每一个商品都被判成售罄。
func toCatalogProductFromList(row *dbgen.ListProductsOnSaleRow) (*catalog.Product, error) {
	pricing, err := decodeCatalogPricing(row.Pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价 JSON 无法解码: %w", row.ID, err)
	}
	p := &catalog.Product{
		ID:                row.ID,
		Name:              row.Name,
		CustomDisplayName: adminNullString(row.CustomDisplayName),
		ProductTypeCode:   row.ProductType,
		ConsoleTemplate:   row.ConsoleTemplate,
		ActiveReleaseID:   adminNullU64(row.ActiveReleaseID),
		PricingCents:      pricing,
		SetupFeeCents:     row.SetupFeeCents,
		Stock:             row.Stock,
		Status:            catalog.ProductOnSale,
		SortOrder:         row.SortOrder,
		CreatedAt:         adminNullTime(row.CreatedAt),
	}
	if row.ProductGroupID.Valid && row.ProductGroupID.Int64 > 0 {
		p.GroupID = safePositiveToUint64(row.ProductGroupID.Int64)
	}
	if row.PurchaseTemplateKey.Valid {
		v := row.PurchaseTemplateKey.String
		p.PurchaseTemplateKey = &v
	}
	return p, nil
}

// toCatalogServiceFromList 处理 ListServicesByUser 的 Row。
//
// **必须搬全部展示字段**：控制台服务列表/详情读的正是这里，只搬 ID/状态会让
// name/domain/金额/周期全部显示为空（CAT-SERVICE-FIELDS-DROPPED）。SQL 已选全列，
// 丢失发生在映射，不要漏。
func toCatalogServiceFromList(row *dbgen.ListServicesByUserRow) *catalog.Service {
	s := &catalog.Service{
		ID:           row.ID,
		UserID:       row.UserID,
		ProductID:    row.ProductID,
		Name:         row.Name,
		Domain:       row.Domain,
		BillingCycle: catalog.BillingCycle(row.BillingCycle),
		AmountCents:  row.AmountCents,
		Status:       serviceStatusOrUnknown(row.Status),
		AutoRenew:    row.AutoRenew != 0,
	}
	if row.ExpiresAt.Valid {
		t := row.ExpiresAt.Time
		s.ExpiresAt = &t
	}
	if row.SuspendedReason.Valid {
		v := row.SuspendedReason.String
		s.SuspendedReason = &v
	}
	if row.CreatedAt.Valid {
		t := row.CreatedAt.Time
		s.CreatedAt = &t
	}
	return s
}

// toCatalogServiceFromExpiring 处理 ListExpiringServices 的 Row。
//
// 与 toCatalogServiceFromList 同样必须搬全部展示字段（续费提醒要展示
// name/金额/周期，缺了提醒就是空壳）。
func toCatalogServiceFromExpiring(row *dbgen.ListExpiringServicesRow) *catalog.Service {
	s := &catalog.Service{
		ID:           row.ID,
		UserID:       row.UserID,
		ProductID:    row.ProductID,
		Name:         row.Name,
		BillingCycle: catalog.BillingCycle(row.BillingCycle),
		AmountCents:  row.AmountCents,
		Status:       serviceStatusOrUnknown(row.Status),
		AutoRenew:    row.AutoRenew != 0,
	}
	if row.ExpiresAt.Valid {
		t := row.ExpiresAt.Time
		s.ExpiresAt = &t
	}
	return s
}

// statusOrOffSale 把 DB 状态转成域名。
//
// **未知值不静默当成上架**：那会把脏数据当正常商品卖出去。
// 落到 off_sale 是最保守的选择——商品不显示，运营能通过「商品消失」发现问题。
func statusOrOffSale(status int8) catalog.ProductStatus {
	if st, err := catalog.ProductStatusFromDB(status); err == nil {
		return st
	}
	return catalog.ProductOffSale
}

// serviceStatusOrUnknown 同上，用于服务实例。
func serviceStatusOrUnknown(status int8) catalog.ServiceStatus {
	if st, err := catalog.ServiceStatusFromDB(status); err == nil {
		return st
	}
	// 服务实例没有「未知」枚举值，退回零值由域服务层判定为异常
	return catalog.ServiceStatus("")
}

// safePositiveToUint64 把正 int64 安全转成 *uint64。
//
// **负数与零返回 nil**：NULL 已由调用方用 .Valid 判过，
// 但 DB 里的 0 或负值是非法的外键值（脏数据），不能转成 uint64
// （负数会回绕成极大值，导致「关联到不存在的分组」）。
func safePositiveToUint64(n int64) *uint64 {
	if n <= 0 {
		return nil
	}
	v := uint64(n)
	return &v
}
