package adapter

// content 域管理端内容补全的适配器。
//
// # 对应关系
//
//	ContentAdminExtraRepo → content.AdminCategoryLister
//	                      → content.AdminMediaLister
//
// 两个接口放在同一个类型上：方法与签名互不冲突，拆开只会让装配层反复传
// 同一个 `*sql.DB`（同一先例见 `ContentAdminRepo`）。
//
// # 为什么与 content.go / content_admin.go 分开
//
//   - `content.go` 实现的是**仓储契约**（ArticleRepository / MediaRepository），
//     由域服务消费；本文件实现的是 **HTTP 层消费方契约**，语义不同：例如
//     前者的 `List` 只按 group 过滤且 group 空表示全部，后者要支持**派生的
//     kind 过滤**（mime 前缀），kind 不是列、只能下推到 SQL 的谓词里。
//   - 本批硬约束不允许执行 `sqlc generate`；`db/queries/content/admin_extra.sql`
//     已登记全部语句（供协调者统一生成），本文件的 SQL 与它逐字等价。
//     生成后可按 `TODO(sqlc)` 注释逐条替换。
//
// # kind 是派生值
//
// `content_media_files` 没有 kind 列。kind 由 mime_type 前缀推出（见
// `internal/content` 的 `mediaKindOf`），**过滤必须下推**：在 Go 里先取一页
// 再筛会让每页条数随 kind 分布抖动，总数也与列表自相矛盾。
//
// # 分类的文章数
//
// 计数用相关子查询而不是 JOIN + GROUP BY：后者会把没有文章的分类整行漏掉
// （LEFT JOIN 才能保住，但那等于手写一次外连接去重）。分类数是个位数，
// 按分类各扫一次 `idx_type_status` 的成本可忽略。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"caiwu/reconstruction/internal/content"
)

// errContentExtraNotReady 是零值适配器被调用时的错误。
var errContentExtraNotReady = errors.New(
	"adapter: content 补全适配器未初始化（请用 NewContentAdminExtraRepo 构造）")

// ContentAdminExtraRepo 实现 content 域补全端点的消费方契约。
type ContentAdminExtraRepo struct {
	db *sql.DB
}

// NewContentAdminExtraRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewContentAdminExtraRepo(db *sql.DB) (*ContentAdminExtraRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ContentAdminExtraRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ content.AdminCategoryLister = (*ContentAdminExtraRepo)(nil)
	_ content.AdminMediaLister    = (*ContentAdminExtraRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 分类（管理端）
// ─────────────────────────────────────────────────────────────

// ListAdminCategories 返回全部分类（含禁用）及其未软删文章数。
//
// 过滤条件只有「文章未软删」：草稿与已下线文章都算数——删除分类前运营需要
// 知道「这个分类下还有几篇草稿」，把它们排除会让计数看起来是 0 而实际有内容。
func (r *ContentAdminExtraRepo) ListAdminCategories(ctx context.Context) ([]content.AdminCategorySummary, error) {
	if r == nil || r.db == nil {
		return nil, errContentExtraNotReady
	}
	// TODO(sqlc): 生成后改调 q.ListContentCategoriesForAdmin。
	rows, err := r.db.QueryContext(ctx, listContentCategoriesForAdminSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询管理端分类失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]content.AdminCategorySummary, 0, 32)
	for rows.Next() {
		var (
			id           uint64
			contentType  string
			name         string
			slug         string
			description  sql.NullString
			status       int8
			sortOrder    int32
			createdBy    sql.NullInt64
			updatedBy    sql.NullInt64
			createdAt    sql.NullTime
			updatedAt    sql.NullTime
			articleCount int64
		)
		if err := rows.Scan(&id, &contentType, &name, &slug, &description, &status,
			&sortOrder, &createdBy, &updatedBy, &createdAt, &updatedAt,
			&articleCount); err != nil {
			return nil, fmt.Errorf("adapter: 扫描管理端分类行失败: %w", err)
		}
		typeValue, err := content.TypeFromDB(contentType)
		if err != nil {
			return nil, fmt.Errorf("adapter: 分类 %d 的内容类型无法解析: %w", id, err)
		}
		categoryStatus, err := content.CategoryStatusFromDB(status)
		if err != nil {
			return nil, fmt.Errorf("adapter: 分类 %d 的启用状态无法解析: %w", id, err)
		}
		category := content.Category{
			ID:          id,
			Type:        typeValue,
			Name:        name,
			Slug:        slug,
			Description: nullStringPtr(description),
			Status:      categoryStatus,
			SortOrder:   sortOrder,
			// ParentID 恒为 nil：当前迁移的 content_categories 没有该列
			// （与 content.go 的 toCategory 说明一致）。
			ParentID: nil,
		}
		// created_at / updated_at 在库里是 NOT NULL；用 .Valid 兜底是为了
		// 容忍驱动差异（部分驱动对 DATETIME 默认值返回 Valid=true），
		// 而不是把它们当作可空列——零值时间在 DTO 层会被渲染成 null。
		if createdAt.Valid {
			category.CreatedAt = createdAt.Time
		}
		if updatedAt.Valid {
			category.UpdatedAt = updatedAt.Time
		}
		category.CreatedBy = optionalPositiveID(createdBy)
		category.UpdatedBy = optionalPositiveID(updatedBy)
		out = append(out, content.AdminCategorySummary{
			Category:     category,
			ArticleCount: articleCount,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历管理端分类结果集失败: %w", err)
	}
	return out, nil
}

// optionalPositiveID 把可空 BIGINT 转成 *uint64；非正值按「无值」处理。
//
// 与 content.go 的 `nullUint64` 不同：那里把负值当数据异常返回 error，
// 而这里的 created_by / updated_by 是**审计附加列**，负值只会影响展示，
// 不该让整个分类列表 500。
func optionalPositiveID(v sql.NullInt64) *uint64 {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	u := uint64(v.Int64)
	return &u
}

// ─────────────────────────────────────────────────────────────
// 媒体库（管理端）
// ─────────────────────────────────────────────────────────────

// ListAdminMedia 分页列出媒体库（可按 group 与派生 kind 过滤）。
//
// 两个过滤条件都**下推**到 SQL（见文件头）。参数顺序：group、kind、group、kind
// ——SQL 里同一参数出现两次，与 `ListProductsForAdmin` 的 narg 展开一致。
func (r *ContentAdminExtraRepo) ListAdminMedia(ctx context.Context, q content.AdminMediaQuery) ([]content.MediaFile, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errContentExtraNotReady
	}
	lim, off, err := mediaPageArgs(q.PageSize, q.Page)
	if err != nil {
		return nil, 0, err
	}
	group, kind, err := mediaFilterArgs(q)
	if err != nil {
		return nil, 0, err
	}
	filter := mediaFilterParams(group, kind)

	// TODO(sqlc): 生成后改调 q.CountMediaFilesForAdmin。
	var total int64
	if err := r.db.QueryRowContext(ctx, countMediaFilesForAdminSQL, filter...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计媒体库失败: %w", err)
	}
	if total == 0 {
		return []content.MediaFile{}, 0, nil
	}

	// TODO(sqlc): 生成后改调 q.ListMediaFilesForAdmin。
	listArgs := append(append([]any{}, filter...), lim, off)
	rows, err := r.db.QueryContext(ctx, listMediaFilesForAdminSQL, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询媒体库失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]content.MediaFile, 0, lim)
	for rows.Next() {
		row, scanErr := scanMediaRow(rows)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描媒体行失败: %w", scanErr)
		}
		file, convErr := toMediaFile(&row)
		if convErr != nil {
			return nil, 0, convErr
		}
		out = append(out, *file)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历媒体结果集失败: %w", err)
	}
	return out, total, nil
}

// mediaFilterArgs 把查询条件收敛成 SQL 参数（空串 / 空 kind 表示不过滤）。
//
// 非法的 group / kind 必须报错而不是当成「不过滤」：静默忽略筛选会让运营
// 以为「这个分组下没有素材」，而实际拿到了全量列表。
func mediaFilterArgs(q content.AdminMediaQuery) (group, kind string, err error) {
	group = strings.TrimSpace(string(q.Group))
	if q.Kind != nil {
		if !q.Kind.Valid() {
			return "", "", fmt.Errorf("adapter: 媒体类型 %q 不在契约闭集内", string(*q.Kind))
		}
		kind = string(*q.Kind)
	}
	return group, kind, nil
}

// mediaPageArgs 把 1-based 的 Page/PageSize 收敛成 LIMIT/OFFSET。
//
// 与 `contentAdminPageArgs` 同口径（默认 20、上限 100、溢出报错）。
func mediaPageArgs(pageSize, page int32) (lim, off int32, err error) {
	if pageSize <= 0 {
		pageSize = contentAdminDefaultPageSize
	}
	if pageSize > contentAdminMaxPageSize {
		pageSize = contentAdminMaxPageSize
	}
	if page <= 0 {
		page = 1
	}
	if page-1 > math.MaxInt32/pageSize {
		return 0, 0, fmt.Errorf("adapter: 媒体分页偏移量溢出 int32（page=%d, page_size=%d）", page, pageSize)
	}
	return pageSize, (page - 1) * pageSize, nil
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/content/admin_extra.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

// listContentCategoriesForAdminSQL **不过滤 status**（运营要看到禁用分类）。
const listContentCategoriesForAdminSQL = `
SELECT c.id, c.content_type, c.name, c.slug, c.description, c.status,
       c.sort_order, c.created_by, c.updated_by, c.created_at, c.updated_at,
       (SELECT COUNT(*)
          FROM content_articles a
         WHERE a.category_id = c.id
           AND a.deleted_at IS NULL) AS article_count
FROM content_categories c
ORDER BY c.content_type ASC, c.sort_order ASC, c.id ASC`

// mediaAdminPredicate 是管理端媒体列表的 WHERE 片段（列表与计数共用）。
//
// 参数顺序固定为「group, kind, kind, kind, kind, kind」：
// group 出现 2 次（空判定 + 等值），kind 出现 6 次（空判定 + 5 个分支）。
// **片段是常量字符串，值全部走 `?`**；调用方按 `mediaFilterParams` 展开。
const mediaAdminPredicate = `
WHERE (? = '' OR group_name = ?)
  AND (? = ''
       OR (? = 'image'
           AND mime_type IS NOT NULL AND mime_type LIKE 'image/%')
       OR (? = 'video'
           AND mime_type IS NOT NULL AND mime_type LIKE 'video/%')
       OR (? = 'document'
           AND mime_type IS NOT NULL
           AND (mime_type LIKE 'text/%'
                OR mime_type LIKE 'application/pdf'
                OR mime_type LIKE 'application/msword%'
                OR mime_type LIKE 'application/vnd.ms-%'
                OR mime_type LIKE 'application/vnd.openxmlformats-officedocument.%'
                OR mime_type LIKE 'application/rtf%'
                OR mime_type LIKE 'application/json%'
                OR mime_type LIKE 'application/xml%'))
       OR (? = 'other'
           AND (mime_type IS NULL
                OR (mime_type NOT LIKE 'image/%'
                    AND mime_type NOT LIKE 'video/%'
                    AND mime_type NOT LIKE 'text/%'
                    AND mime_type NOT LIKE 'application/pdf'
                    AND mime_type NOT LIKE 'application/msword%'
                    AND mime_type NOT LIKE 'application/vnd.ms-%'
                    AND mime_type NOT LIKE 'application/vnd.openxmlformats-officedocument.%'
                    AND mime_type NOT LIKE 'application/rtf%'
                    AND mime_type NOT LIKE 'application/json%'
                    AND mime_type NOT LIKE 'application/xml%'))))`

// mediaFilterParams 按 mediaAdminPredicate 的占位符顺序展开参数。
//
// 把「参数顺序」集中在一个函数里：列表、计数、以及将来的第三条查询都复用它，
// 占位符数量变化时只有这里需要改（漏改会被 sqlmock 用例按参数顺序抓住）。
func mediaFilterParams(group, kind string) []any {
	return []any{group, group, kind, kind, kind, kind, kind}
}

// listMediaFilesForAdminSQL 与 countMediaFilesForAdminSQL 的 WHERE 必须逐字一致。
const listMediaFilesForAdminSQL = `
SELECT id, filename, path, url, mime_type, size_bytes, width, height,
       group_name, disk, object_key, uploaded_by, created_at, updated_at
FROM content_media_files` + mediaAdminPredicate + `
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`

const countMediaFilesForAdminSQL = `
SELECT COUNT(*)
FROM content_media_files` + mediaAdminPredicate
