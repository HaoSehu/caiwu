package adapter

// content 域「站点（site）+ 管理端写」的适配器。
//
// # 对应关系
//
//	ContentSiteRepo → content.SiteSettingsStore  （ListGroup / UpsertGroup）
//	                → content.SiteCatalogReader   （GetSiteProduct / ListVisibleRootGroups / GetActiveAttributeSchema）
//	ContentWriteRepo → content.ArticleDeleter     （DeleteArticle）
//	                 → content.CategoryCreator    （InsertCategory）
//
// 两类能力各一个类型：设置/商品是**读**路径（公开端点用），删除/建分类是
// **写**路径（管理端用）。拆开的收益是装配层可以只给公开组注入读实现——
// 一个类型同时实现两者会让「只想公开可读」的装配也持有写句柄。
//
// # SQL 全部登记在 `db/queries/content/site.sql`
//
// 本批硬规则不允许执行 `sqlc generate`，因此这里的 SQL 以**手写常量**落地，
// 与 site.sql 逐字等价；`content_site_sql_test.go` 的源文件守卫把它们钉在一起，
// 协调者执行 generate 后可按 `TODO(sqlc)` 注释逐条替换。
//
// # 设置读的降级语义
//
// `platform_settings` 尚未迁移（MySQL 1146）时 ListGroup 返回
// `content.ErrSiteSettingsUnavailable`，由域层回落内置默认值——
// 一次未执行的迁移不应该让官网首页变成 500。写路径**不降级**：
// 保存成功却什么都没写进去，比明确失败难查得多（见 UpsertGroup）。
//
// # 1062 的键名区分
//
// `content_categories` 有两个业务唯一键：uk_type_name 与 uk_type_slug。
// 两者对客户端的含义不同（改名字 vs 换 slug），因此在适配器里按驱动错误的
// 键名拆成两个哨兵，而不是笼统报「重复」。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/content"
)

// errSiteAdapterNotReady 是零值适配器被调用时的错误。
var errSiteAdapterNotReady = errors.New(
	"adapter: content 站点适配器未初始化（请用 NewContentSiteRepo 构造）")

// ─────────────────────────────────────────────────────────────
// 站点：设置 + 商品投影
// ─────────────────────────────────────────────────────────────

// ContentSiteRepo 实现站点端点的两个消费方契约。
type ContentSiteRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewContentSiteRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewContentSiteRepo(db *sql.DB) (*ContentSiteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ContentSiteRepo）")
	}
	return &ContentSiteRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ content.SiteSettingsStore    = (*ContentSiteRepo)(nil)
	_ content.SiteCatalogReader    = (*ContentSiteRepo)(nil)
	_ content.SiteSmsPackageReader = (*ContentSiteRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *ContentSiteRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errSiteAdapterNotReady
	}
	return nil
}

// ListGroup 读一个设置分组（按 item_key 升序，由 SQL 保证）。
//
// 空分组返回空 map + nil：调用方据「有没有行」决定是否回落默认值。
// 表不存在返回 content.ErrSiteSettingsUnavailable（读路径的降级信号）。
func (r *ContentSiteRepo) ListGroup(ctx context.Context, group string) (map[string]content.SiteSetting, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	group = strings.TrimSpace(group)
	if group == "" {
		return nil, errors.New("adapter: ListGroup 的 group 不能为空")
	}
	rows, err := r.q.ListPlatformSettingsByGroup(ctx, group)
	if err != nil {
		if isMissingTable(err) {
			return nil, content.ErrSiteSettingsUnavailable
		}
		return nil, fmt.Errorf("adapter: 读取站点设置分组 %q 失败: %w", group, err)
	}
	out := make(map[string]content.SiteSetting, len(rows))
	for i := range rows {
		var updatedAt *sql.NullTime = &rows[i].UpdatedAt
		setting := content.SiteSetting{Value: rows[i].ItemValue.String}
		if updatedAt.Valid {
			t := updatedAt.Time
			setting.UpdatedAt = &t
		}
		out[rows[i].ItemKey] = setting
	}
	return out, nil
}

// UpsertGroup 在同一事务内写入一组键值。
//
// **不降级**：表不存在时返回普通错误（→ 500），不返回
// ErrSiteSettingsUnavailable——那是读路径的「回落默认值」信号，写路径收到它
// 会以为可以假装成功。
func (r *ContentSiteRepo) UpsertGroup(ctx context.Context, group string, values map[string]string) error {
	if err := r.ready(); err != nil {
		return err
	}
	group = strings.TrimSpace(group)
	if group == "" {
		return errors.New("adapter: UpsertGroup 的 group 不能为空")
	}
	if len(values) == 0 {
		// 空集合不开启事务：调用方已经过滤掉了全部键。
		return nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启设置写入事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := r.q.WithTx(tx)
	for key, value := range values {
		key = strings.TrimSpace(key)
		if key == "" {
			return errors.New("adapter: UpsertGroup 的 item_key 不能为空")
		}
		if uerr := qtx.UpsertPlatformSetting(ctx, dbgen.UpsertPlatformSettingParams{
			GroupKey:  group,
			ItemKey:   key,
			ItemValue: sql.NullString{String: value, Valid: true},
		}); uerr != nil {
			if isMissingTable(uerr) {
				return fmt.Errorf("adapter: 平台设置表尚未迁移（无法写入分组 %q）: %w", group, uerr)
			}
			return fmt.Errorf("adapter: 写入设置 %s.%s 失败: %w", group, key, uerr)
		}
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交设置写入事务失败: %w", cerr)
	}
	return nil
}

// GetSiteProduct 按主键读商品投影（含已下架，**不含已软删**）。
//
// 无行 / 软删返回 content.ErrSiteProductNotFound（上层一律 404，
// 反枚举：软删原因不对外区分）。
func (r *ContentSiteRepo) GetSiteProduct(ctx context.Context, id uint64) (*content.SiteProduct, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.GetSiteProductByID。
	row := r.db.QueryRowContext(ctx, getSiteProductByIDSQL, id)

	var (
		productID     uint64
		groupID       sql.NullInt64
		productType   string
		pricing       json.RawMessage
		setupFeeCents int64
		stock         int32
		status        int8
		billingMode   string
	)
	if err := row.Scan(&productID, &groupID, &productType, &pricing,
		&setupFeeCents, &stock, &status, &billingMode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, content.ErrSiteProductNotFound
		}
		return nil, fmt.Errorf("adapter: 查询站点商品 %d 失败: %w", id, err)
	}

	cents, err := parseSitePricingCents(pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价配置无法解析: %w", id, err)
	}
	// 对外状态是派生值：库里的 status 只有 0/1，sold_out 由「上架 + 库存 0」
	// 推出（与 catalog.Domain 的 ProductStatus.EffectiveFromStock 同口径）。
	// 非法 status 必须在这里失败：见 siteProductStatus 的说明。
	effectiveStatus, err := siteProductStatus(status, stock)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的状态列不可用: %w", id, err)
	}
	product := &content.SiteProduct{
		ID:            productID,
		ProductType:   productType,
		BillingMode:   billingMode,
		PricingCents:  cents,
		SetupFeeCents: setupFeeCents,
		Stock:         stock,
		Status:        effectiveStatus,
	}
	if groupID.Valid && groupID.Int64 > 0 {
		group := uint64(groupID.Int64)
		product.GroupID = &group
	}
	return product, nil
}

// siteProductStatus 把库里的 0/1 状态与库存合成对外状态。
//
// 非法 status（不是 0/1）报内部错误而不是猜一个：状态决定能否售卖，
// 猜错会让一个下架商品以 15 元月付出现在官网（或反之）。
//
// 迁移前这里返回空串，而空串既不是 on_sale 也不是 off_sale：
// `Sellable()` 判 false、报价端点报 409「商品已下架」，于是「库里的
// status 脏了」被伪装成「这个商品下架了」——运营查不到任何线索。
// 迁移检查器允许 status 只取 0/1（`ck_products_status`），因此真出现
// 其他值时那是数据损坏或 schema 漂移，必须显式失败。
func siteProductStatus(status int8, stock int32) (string, error) {
	switch status {
	case 0:
		return "off_sale", nil
	case 1:
		if stock == 0 {
			return "sold_out", nil
		}
		return "on_sale", nil
	default:
		return "", fmt.Errorf("status 取值 %d 不在 0/1 闭集内（库约束 ck_products_status 被绕过）", status)
	}
}

// parseSitePricingCents 解析 `catalog_products.pricing`（{周期: 整数分}）。
//
// 未知周期与负价报错而非跳过：定价配置写错时跳过会让某个周期看起来
// 「没有价格」，事后无从分辨是配置错还是确实不卖该周期。
func parseSitePricingCents(raw json.RawMessage) (map[string]int64, error) {
	if len(raw) == 0 {
		return map[string]int64{}, nil
	}
	var pricing map[string]int64
	if err := json.Unmarshal(raw, &pricing); err != nil {
		return nil, fmt.Errorf("pricing 不是 {周期: 整数分} 形状: %w", err)
	}
	for cycle, cents := range pricing {
		if strings.TrimSpace(cycle) == "" {
			return nil, errors.New("pricing 出现空周期键")
		}
		if cents < 0 {
			return nil, fmt.Errorf("周期 %s 的价格为负：%d 分", cycle, cents)
		}
	}
	return pricing, nil
}

// ListVisibleRootGroups 列出一级商品分组（只取前台可见）。
func (r *ContentSiteRepo) ListVisibleRootGroups(ctx context.Context) ([]content.SiteProductGroup, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.ListVisibleRootProductGroups。
	rows, err := r.db.QueryContext(ctx, listVisibleRootProductGroupsSQL)
	if err != nil {
		if isMissingTable(err) {
			// catalog 表尚未迁移：首页降级为空分组列表（与设置读同一取舍）。
			return []content.SiteProductGroup{}, nil
		}
		return nil, fmt.Errorf("adapter: 查询站点商品分组失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]content.SiteProductGroup, 0, 16)
	for rows.Next() {
		var (
			id          uint64
			name        string
			slug        sql.NullString
			productType sql.NullString
		)
		if err := rows.Scan(&id, &name, &slug, &productType); err != nil {
			return nil, fmt.Errorf("adapter: 扫描站点商品分组失败: %w", err)
		}
		out = append(out, content.SiteProductGroup{
			ID:          id,
			Name:        name,
			Slug:        slug.String,
			ProductType: productType.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历站点商品分组失败: %w", err)
	}
	return out, nil
}

// GetActiveAttributeSchema 返回产品类型当前生效的 schema_json（无版本 → nil, nil）。
func (r *ContentSiteRepo) GetActiveAttributeSchema(ctx context.Context, productTypeCode string) (json.RawMessage, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(productTypeCode)
	if code == "" {
		// 未登记的产品类型：没有 schema 是正常状态（上层按空对象下发）。
		return nil, nil
	}
	// TODO(sqlc): 生成后改调 q.GetActiveAttributeSchemaJSON。
	var raw json.RawMessage
	err := r.db.QueryRowContext(ctx, getActiveAttributeSchemaJSONSQL, code).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isMissingTable(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 读取属性 Schema（类型 %q）失败: %w", code, err)
	}
	return raw, nil
}

// ListOnSale 返回上架（`status = 1`）的短信资源包规格，按 (sort_order, id) 升序。
//
// 跨域只读：表属于 sms 域（`sms_package_skus`），本适配器只做投影，不写任何列。
// **不查** `description` / `created_at` / `updated_at`，也**不查**
// `sms_resource_packs.unit_price_cents`——按条折算的单价能反推平台毛利，
// 官网（`security: []`，匿名可读）绝不能拿到它。
//
// 表尚未迁移时返回空切片 + nil：官网应显示「暂不可购买」，而不是整页 500。
// 这与 `ListVisibleRootGroups` 对 catalog 表的降级口径一致。
func (r *ContentSiteRepo) ListOnSale(ctx context.Context) ([]content.SiteSmsPackageSKU, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.ListSmsPackageSkusOnSale（smc_package.sql 已登记）。
	rows, err := r.db.QueryContext(ctx, listSiteSmsPackageSkusOnSaleSQL)
	if err != nil {
		if isMissingTable(err) {
			return []content.SiteSmsPackageSKU{}, nil
		}
		return nil, fmt.Errorf("adapter: 查询短信资源包货架失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]content.SiteSmsPackageSKU, 0, 16)
	for rows.Next() {
		var (
			id           uint64
			name         string
			messages     uint32
			priceCents   int64
			validityDays uint32
			status       bool
		)
		if err := rows.Scan(&id, &name, &messages, &priceCents, &validityDays, &status); err != nil {
			return nil, fmt.Errorf("adapter: 扫描短信资源包货架失败: %w", err)
		}
		out = append(out, content.SiteSmsPackageSKU{
			ID:           id,
			Name:         name,
			Messages:     int64(messages),
			PriceCents:   priceCents,
			ValidityDays: int64(validityDays),
			Enabled:      status,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历短信资源包货架失败: %w", err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 管理端写：软删文章 + 新建分类
// ─────────────────────────────────────────────────────────────

// ContentWriteRepo 实现管理端写端点的两个消费方契约。
type ContentWriteRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewContentWriteRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewContentWriteRepo(db *sql.DB) (*ContentWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ContentWriteRepo）")
	}
	return &ContentWriteRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言。
var (
	_ content.ArticleDeleter  = (*ContentWriteRepo)(nil)
	_ content.CategoryCreator = (*ContentWriteRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *ContentWriteRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errors.New("adapter: content 写适配器未初始化（请用 NewContentWriteRepo 构造）")
	}
	return nil
}

// DeleteArticle 软删文章（CAS：仅当尚未软删）。
//
//   - 影响行数 1 → 成功；
//   - 影响行数 0 → 再读一次主键：有行则是「已被删」（ErrArticleAlreadyDeleted，
//     → 409），无行则是「不存在」（ErrArticleNotFound，→ 404）。
//
// 第二次读与 UPDATE 之间仍有窗口（并发硬删），但两条错误对客户端都意味着
// 「这篇删不了，刷新看看」，不存在「把别人的文章删掉」的风险。
func (r *ContentWriteRepo) DeleteArticle(ctx context.Context, id, actorID uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	if id == 0 {
		return content.ErrArticleNotFound
	}
	if actorID == 0 {
		return errors.New("adapter: 删除文章的审计主体不能为 0")
	}
	// TODO(sqlc): 生成后改调 q.SoftDeleteArticle。
	res, err := r.db.ExecContext(ctx, softDeleteArticleSQL, actorID, id)
	if err != nil {
		return fmt.Errorf("adapter: 软删文章 %d 失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取软删文章 %d 的影响行数失败: %w", id, err)
	}
	if affected > 0 {
		return nil
	}
	// 0 行受影响：区分「已被删」与「不存在」。
	var exists uint64
	if qerr := r.db.QueryRowContext(ctx, articleExistsSQL, id).Scan(&exists); qerr != nil {
		if errors.Is(qerr, sql.ErrNoRows) {
			return content.ErrArticleNotFound
		}
		return fmt.Errorf("adapter: 确认文章 %d 是否存在失败: %w", id, qerr)
	}
	return content.ErrArticleAlreadyDeleted
}

// InsertCategory 新建分类并回读（拿 DB 生成的时间戳）。
//
// 1062 按键名拆成两个哨兵：uk_type_name → ErrCategoryNameTaken（改名字），
// uk_type_slug → ErrCategorySlugTaken（换 slug 重试）。**不透出驱动原文**：
// 1062 的消息里含冲突键值（即分类名），把它拼进错误文本会出现在日志与
// 响应里，而分类名可能是尚未公开的运营文案。
func (r *ContentWriteRepo) InsertCategory(ctx context.Context, in *content.CategoryInput) (*content.Category, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, errors.New("adapter: 分类输入不能为 nil")
	}
	status, err := in.Status.DBValue()
	if err != nil {
		return nil, err
	}
	contentType := string(in.Type)

	// TODO(sqlc): 生成后改调 q.InsertContentCategory。
	res, err := r.db.ExecContext(ctx, insertContentCategorySQL,
		contentType, in.Name, in.Slug, nullString(in.Description), status,
		in.SortOrder, in.ActorID, in.ActorID)
	if err != nil {
		if dup := categoryDuplicateSentinel(err); dup != nil {
			return nil, dup
		}
		return nil, fmt.Errorf("adapter: 新建分类失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取新分类自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return nil, fmt.Errorf("adapter: 新建分类后得到非法自增 ID %d", id)
	}

	row, err := r.q.GetCategoryByID(ctx, uint64(id))
	if err != nil {
		return nil, fmt.Errorf("adapter: 回读新分类 %d 失败: %w", id, err)
	}
	created, err := toCategory(&row)
	if err != nil {
		return nil, err
	}
	return created, nil
}

// categoryDuplicateSentinel 把 1062 翻译成对应哨兵（按键名区分）。
//
// 1062 的消息形如 `Duplicate entry 'notice-公告' for key 'content_categories.uk_type_name'`。
// 按 `uk_type_name` / `uk_type_slug` 子串判定；两者都不含时按 slug 处理
// （slug 是候选重试唯一能自动消解的那一个，误判的代价是多重试一次）。
func categoryDuplicateSentinel(err error) error {
	var myErr *mysql.MySQLError
	if !errors.As(err, &myErr) || myErr.Number != 1062 {
		return nil
	}
	msg := strings.ToLower(myErr.Message)
	if strings.Contains(msg, "uk_type_name") {
		return content.ErrCategoryNameTaken
	}
	return content.ErrCategorySlugTaken
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/content/site.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

// softDeleteArticleSQL 只写 deleted_at / updated_by / updated_at，**不改 slug**。
// 参数顺序：(updated_by, id)——与 site.sql 的 sqlc 命名参数展开顺序一致。
const softDeleteArticleSQL = `
UPDATE content_articles
SET deleted_at = CURRENT_TIMESTAMP(3),
    updated_by = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ?
  AND deleted_at IS NULL`

// articleExistsSQL 用于区分「已被删」与「不存在」（0 行受影响后的重读）。
const articleExistsSQL = `
SELECT id FROM content_articles WHERE id = ?`

// insertContentCategorySQL 参数顺序：
// (content_type, name, slug, description, status, sort_order, created_by, updated_by)。
const insertContentCategorySQL = `
INSERT INTO content_categories (
  content_type, name, slug, description, status, sort_order, created_by, updated_by
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

// getSiteProductByIDSQL 站点商品投影（含已下架，不含已软删）。
const getSiteProductByIDSQL = `
SELECT p.id, p.product_group_id, p.product_type, p.pricing, p.setup_fee_cents,
       p.stock, p.status, COALESCE(t.billing_mode, '') AS billing_mode
FROM catalog_products p
LEFT JOIN catalog_product_types t ON t.code = p.product_type
WHERE p.id = ?
  AND p.deleted_at IS NULL`

// listVisibleRootProductGroupsSQL 站点首页的一级分组（只取前台可见）。
const listVisibleRootProductGroupsSQL = `
SELECT id, name, slug, product_type
FROM catalog_first_product_groups
WHERE is_visible = 1
ORDER BY sort_order ASC, id ASC`

// getActiveAttributeSchemaJSONSQL 产品类型当前生效的属性 Schema。
const getActiveAttributeSchemaJSONSQL = `
SELECT schema_json
FROM catalog_attribute_schemas
WHERE product_type_code = ?
  AND is_active = 1
ORDER BY version DESC
LIMIT 1`

// listSiteSmsPackageSkusOnSaleSQL 站点货架的短信资源包规格（只取上架）。
//
// 列集**只有六个**：契约 `SmsPackageSku` 声明的 id/name/messages/price_cents，
// 加上可选的 validity_days / enabled（enabled 由 `status = 1` 过滤推出）。
// 不取 `description` / `sort_order` / `code`：排序在 SQL 里完成，文案不经本端点下发。
//
// `count` 是 MySQL 关键字，必须用反引号。
const listSiteSmsPackageSkusOnSaleSQL = `
SELECT id, name, ` + "`count`" + `, price_cents, valid_days, status
FROM sms_package_skus
WHERE status = 1
ORDER BY sort_order ASC, id ASC`
