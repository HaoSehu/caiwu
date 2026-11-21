package adapter

// catalog 域营销组的适配器（`catalog.MarketingGroupReader` / `Writer`）。
//
// # 对应端点
//
//	GET  /api/v1/admin/marketing_groups → ListMarketingGroups
//	POST /api/v1/admin/marketing_groups → CreateMarketingGroup
//
// 两个接口实现在同一个类型上：方法与签名互不冲突，拆开只会让装配层
// 反复传同一个 `*sql.DB`（同一先例见 `CatalogAdminExtraRepo`）。
//
// # 表的选择
//
// 本体 `catalog_product_groups`、成员 `catalog_product_group_items`
// （均 000011 建，旧库 `marketing_product_groups` / `marketing_product_group_items`
// 按 TABLE-MAP.md 一对一改名带域前缀）。理由见
// `internal/catalog/marketing_group.go` 文件头：这两张是**唯一带域内外键**的
// 营销组表，引用完整性由它们承担。
//
// # 列表的 N+1 规避
//
// 列表端点必须返回每个组的 `product_ids`。逐组查询是最直观的写法，但会让
// 「20 个组 = 21 条 SQL」。这里改成两步：一次取全部组，再一次用
// `IN (...)` 批量取全部成员，在 Go 侧按 group_id 归组。
// 两条查询之间没有事务：营销组是低频配置数据，读到「组已创建但成员还没插完」
// 的中间态不会发生——建组与圈品是同一个事务（见 CreateMarketingGroup），
// 对读侧而言它们要么都可见、要么都不可见。
//
// # 手写 SQL 与 sqlc
//
// 与 `catalog_write.go` / `catalog_release_write.go` 同一先例：本批硬约束
// 不允许执行 `sqlc.generate`。SQL 在本文件内以常量形式手写，与
// `db/queries/catalog/product_approval.sql` 逐字等价（空白归一后）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// errCatalogMarketingGroupNotReady 表示零值适配器被调用。
var errCatalogMarketingGroupNotReady = errors.New(
	"adapter: catalog 营销组适配器未初始化（请用 NewCatalogMarketingGroupRepo 构造）")

// CatalogMarketingGroupRepo 实现 `catalog.MarketingGroupReader` 与
// `catalog.MarketingGroupWriter`。
type CatalogMarketingGroupRepo struct {
	db *sql.DB
}

// NewCatalogMarketingGroupRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogMarketingGroupRepo(db *sql.DB) (*CatalogMarketingGroupRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（CatalogMarketingGroupRepo）")
	}
	return &CatalogMarketingGroupRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ catalog.MarketingGroupReader = (*CatalogMarketingGroupRepo)(nil)
	_ catalog.MarketingGroupWriter = (*CatalogMarketingGroupRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *CatalogMarketingGroupRepo) ready() error {
	if r == nil || r.db == nil {
		return errCatalogMarketingGroupNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 读
// ─────────────────────────────────────────────────────────────

// ListMarketingGroups 返回全部营销组（含成员商品 ID）。
//
// 两条查询而不是一条 JOIN：JOIN 会让「没有成员的组」在结果里丢失
// （除非 LEFT JOIN + 在 Go 侧去重组行），而空组是合法且需要展示的状态。
func (r *CatalogMarketingGroupRepo) ListMarketingGroups(ctx context.Context) ([]catalog.MarketingGroup, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, listMarketingGroupsSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询营销组列表失败: %w", err)
	}
	defer rows.Close()

	groups := make([]catalog.MarketingGroup, 0, 16)
	ids := make([]uint64, 0, 16)
	for rows.Next() {
		var (
			g         catalog.MarketingGroup
			sortOrder uint32
			createdAt sql.NullTime
			updatedAt sql.NullTime
		)
		if scanErr := rows.Scan(&g.ID, &g.Name, &sortOrder, &createdAt, &updatedAt); scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描营销组行失败: %w", scanErr)
		}
		g.SortOrder = sortOrder
		g.CreatedAt = adminNullTime(createdAt)
		g.ProductIDs = []uint64{}
		groups = append(groups, g)
		ids = append(ids, g.ID)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("adapter: 遍历营销组结果集失败: %w", rowsErr)
	}
	if len(groups) == 0 {
		return groups, nil
	}

	items, err := r.listGroupItems(ctx, ids)
	if err != nil {
		return nil, err
	}
	// 归组：items 已按 (group_id, product_id) 排序，因此每组的 ID 天然升序。
	index := make(map[uint64]int, len(groups))
	for i := range groups {
		index[groups[i].ID] = i
	}
	for _, item := range items {
		if at, ok := index[item.groupID]; ok {
			groups[at].ProductIDs = append(groups[at].ProductIDs, item.productID)
		}
	}
	return groups, nil
}

// marketingGroupItem 是成员查询的一行。
type marketingGroupItem struct {
	groupID   uint64
	productID uint64
}

// listGroupItems 批量取多个组的成员。
//
// group_ids 为空时**不查询**：`IN ()` 是语法错误（sqlc.slice 展开后同理）。
func (r *CatalogMarketingGroupRepo) listGroupItems(ctx context.Context, groupIDs []uint64) ([]marketingGroupItem, error) {
	if len(groupIDs) == 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, expandInList(listMarketingGroupItemsSQL, len(groupIDs)), uint64Args(groupIDs)...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询营销组成员失败: %w", err)
	}
	defer rows.Close()

	out := make([]marketingGroupItem, 0, len(groupIDs)*4)
	for rows.Next() {
		var item marketingGroupItem
		if scanErr := rows.Scan(&item.groupID, &item.productID); scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描营销组成员行失败: %w", scanErr)
		}
		out = append(out, item)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("adapter: 遍历营销组成员结果集失败: %w", rowsErr)
	}
	return out, nil
}

// expandInList 把查询里的单个 `?` 展开成 n 个逗号分隔的 `?`。
//
// 参数值全部走占位符（不是字符串拼接）：`IN` 列表的长度来自请求体里的商品数，
// 拼字符串会开一个 SQL 注入面。n 已由域层限制在 1000 以内
// （`marketingGroupProductsMax`），这里只需要拼 `?, ?, ?`。
//
// 只替换**第一个** `?`：调用方的查询常量都只有这一处 IN 占位符，
// 全局替换会把 WHERE 里的其它占位符一起展开成错误的形状。
func expandInList(query string, n int) string {
	if n <= 0 {
		return query
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Replace(query, "?", strings.Join(parts, ", "), 1)
}

// uint64Args 把 ID 切片转成 `[]any` 供 QueryContext 展开。
func uint64Args(ids []uint64) []any {
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	return args
}

// ─────────────────────────────────────────────────────────────
// 写
// ─────────────────────────────────────────────────────────────

// CreateMarketingGroup 新建营销组并圈品。
//
// 事务步骤：
//  1. 校验请求里的商品 ID 全部存在且未软删（一次 COUNT 查询）；
//  2. INSERT 营销组本体（撞 uk_name → ErrMarketingGroupNameConflict）；
//  3. 逐条 INSERT 成员（外键兜底并发删除）；
//  4. 回读成员（响应要回显 product_ids）。
//
// 为什么不先查重名称：先查后插在并发下仍会撞唯一键，多一次往返只会让
// 「查到了但插不进去」成为另一条需要解释的路径。1062 直接翻译成 409。
func (r *CatalogMarketingGroupRepo) CreateMarketingGroup(
	ctx context.Context, in catalog.MarketingGroupCreateInput,
) (*catalog.MarketingGroup, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var groupID uint64
	err := runApprovalInTx(ctx, r.db, "catalog 新建营销组", func(tx *sql.Tx) error {
		// 1. 商品存在性
		if err := assertProductsExist(ctx, tx, in.ProductIDs); err != nil {
			return err
		}
		// 2. 建组
		res, execErr := tx.ExecContext(ctx, insertMarketingGroupSQL, in.Name, uint32(0))
		if execErr != nil {
			return translateMarketingGroupError(execErr, "新建营销组")
		}
		id, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("adapter: 读取新建营销组自增 ID 失败: %w", idErr)
		}
		if id <= 0 {
			return fmt.Errorf("adapter: 新建营销组返回非法自增 ID %d", id)
		}
		groupID = uint64(id)
		// 3. 圈品
		for _, productID := range in.ProductIDs {
			if _, itemErr := tx.ExecContext(ctx, insertMarketingGroupItemSQL, groupID, productID); itemErr != nil {
				return translateMarketingGroupError(itemErr, "圈选营销组商品")
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 事务外回读：成员 ID 与创建时间（created_at 只在提交后按库时钟可见）。
	// 回读失败不回滚——组已提交，把一次成功的创建报成失败会让运营重试并撞
	// uk_name。此时返回一个只带 ID 的最小行，由响应层输出 product_ids=[]。
	group, readErr := r.getMarketingGroup(ctx, groupID)
	if readErr != nil {
		return nil, readErr
	}
	return group, nil
}

// getMarketingGroup 回读一个营销组（含成员）。
//
// 回读失败**不**回滚事务：组与成员已在同一事务内提交，把一次成功的创建
// 报成失败会让运营重试并撞 uk_name。这里返回错误只是让响应变成 500，
// 而数据是一致的——下次列表查询能看到这个组。
func (r *CatalogMarketingGroupRepo) getMarketingGroup(ctx context.Context, id uint64) (*catalog.MarketingGroup, error) {
	var (
		g         catalog.MarketingGroup
		sortOrder uint32
		createdAt sql.NullTime
		updatedAt sql.NullTime
	)
	if err := r.db.QueryRowContext(ctx, getMarketingGroupSQL, id).
		Scan(&g.ID, &g.Name, &sortOrder, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// INSERT 刚提交、主键来自 LastInsertId，读不到说明事务隔离级别
			// 或连接配置异常（例如读从库延迟）。按内部错误上报，不伪装成 404。
			return nil, fmt.Errorf("adapter: 回读刚创建的营销组 %d 未命中（数据一致性异常）", id)
		}
		return nil, fmt.Errorf("adapter: 回读营销组 %d 失败: %w", id, err)
	}
	g.SortOrder = sortOrder
	g.CreatedAt = adminNullTime(createdAt)
	g.ProductIDs = []uint64{}

	ids, err := r.listMarketingGroupProductIDs(ctx, id)
	if err != nil {
		return nil, err
	}
	g.ProductIDs = ids
	return &g, nil
}

// listMarketingGroupProductIDs 读一个组的全部商品 ID（升序）。
func (r *CatalogMarketingGroupRepo) listMarketingGroupProductIDs(ctx context.Context, id uint64) ([]uint64, error) {
	rows, err := r.db.QueryContext(ctx, listMarketingGroupProductsSQL, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询营销组 %d 的商品失败: %w", id, err)
	}
	defer rows.Close()

	out := make([]uint64, 0, 8)
	for rows.Next() {
		var productID uint64
		if scanErr := rows.Scan(&productID); scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描营销组商品行失败: %w", scanErr)
		}
		out = append(out, productID)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("adapter: 遍历营销组商品结果集失败: %w", rowsErr)
	}
	return out, nil
}

// assertProductsExist 校验请求里的商品 ID 全部存在且未软删。
//
// 单条 COUNT 查询：不做逐 ID 往返。返回的 matched 必须等于去重后的请求数，
// 否则至少一个 ID 不存在——错误信息**不列出具体 ID**（那是客户端已知道的信息，
// 列出来反而会让响应体随请求长度膨胀成另一个 DoS 面）。
func assertProductsExist(ctx context.Context, tx *sql.Tx, productIDs []uint64) error {
	if len(productIDs) == 0 {
		return nil
	}
	query := expandInList(countExistingProductsSQL, len(productIDs))
	var matched int64
	if err := tx.QueryRowContext(ctx, query, uint64Args(productIDs)...).Scan(&matched); err != nil {
		return fmt.Errorf("adapter: 校验营销组商品存在性失败: %w", err)
	}
	if matched != int64(len(productIDs)) {
		return catalog.ErrMarketingGroupProductMissing
	}
	return nil
}

// translateMarketingGroupError 把 MySQL 具体错误翻译成域哨兵。
//
//   - 1062：撞 `uk_name` → 名称已存在（409）；
//   - 1452：外键指向不存在的商品/组 → 商品不存在。理论上 `assertProductsExist`
//     已挡住，并发删除商品会走到这里；
//   - 其余包装成带动作的描述。
func translateMarketingGroupError(err error, action string) error {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1062:
			return catalog.ErrMarketingGroupNameConflict
		case 1451, 1452:
			return catalog.ErrMarketingGroupProductMissing
		}
	}
	return fmt.Errorf("adapter: %s失败: %w", action, err)
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/product_approval.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const (
	// listMarketingGroupsSQL 全部营销组，按 (sort_order, id) 升序。
	//
	// 不分页：契约的响应是 `{data: [...]}` 而非分页信封。营销组是低频配置数据，
	// 全量返回比让前端猜 page_size 更实际。
	listMarketingGroupsSQL = `
SELECT id, name, sort_order, created_at, updated_at
FROM catalog_product_groups
ORDER BY sort_order, id`

	// listMarketingGroupItemsSQL 批量取成员（`?` 会被展开成 n 个占位符）。
	listMarketingGroupItemsSQL = `
SELECT marketing_product_group_id, product_id
FROM catalog_product_group_items
WHERE marketing_product_group_id IN (?)
ORDER BY marketing_product_group_id, product_id`

	// insertMarketingGroupSQL 新建营销组。
	//
	// 撞 `uk_name` 时返回 1062，由 translateMarketingGroupError 翻成 409。
	// 不先 SELECT 查重：先查后插在并发下仍会撞唯一键。
	insertMarketingGroupSQL = `
INSERT INTO catalog_product_groups (name, sort_order)
VALUES (?, ?)`

	// insertMarketingGroupItemSQL 圈一个商品。
	//
	// 逐条插入而不是批量：批量无法定位「哪一个商品不存在」，
	// 而外键 1452 的错误信息只给约束名。
	insertMarketingGroupItemSQL = `
INSERT INTO catalog_product_group_items (marketing_product_group_id, product_id)
VALUES (?, ?)`

	// countExistingProductsSQL 校验商品存在性（排除已软删）。
	//
	// 软删商品仍可保留在历史营销组里，但**新圈品**只允许未删除商品：
	// 圈一个已删商品等于给一个买不到的东西打折。
	countExistingProductsSQL = `
SELECT COUNT(*) AS matched
FROM catalog_products
WHERE deleted_at IS NULL AND id IN (?)`

	// getMarketingGroupSQL 回读一个营销组本体。
	getMarketingGroupSQL = `
SELECT id, name, sort_order, created_at, updated_at
FROM catalog_product_groups
WHERE id = ?`

	// listMarketingGroupProductsSQL 回读一个组的商品 ID（升序）。
	listMarketingGroupProductsSQL = `
SELECT product_id
FROM catalog_product_group_items
WHERE marketing_product_group_id = ?
ORDER BY product_id`
)
