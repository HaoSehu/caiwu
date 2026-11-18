package adapter

// content 域仓储适配器：文章 / 分类 / 媒体库。
//
// # 为什么本文件里有手写 SQL
//
// `db/queries/content/content.sql` 目前只生成了「详情 / 公开列表（仅按
// content_type）/ 分类列表 / 媒体列表（分组必填）/ 媒体登记 / 状态 CAS」。
// 而 content 域仓储契约还要求：
//   - 公开列表支持 category_id 过滤与 `publish_at <= now`（定时发布），
//     且状态 CAS 必须一并写回 publish_at / last_published_at / updated_by；
//   - 公开列表与计数的 WHERE 必须逐字一致（否则分页会「最后一页为空」）；
//   - 媒体列表 group 为空表示不过滤；
//   - 按内容指纹查重。
//
// 本批硬约束不允许改 `db/queries` 与 `db/gen`（生成物），因此这些缺口用
// **手写 SQL** 补齐（项目允许 sqlc + 手写 SQL，禁止的是 ORM）。列清单集中在
// `articleSelectColumns` / `mediaSelectColumns` 两个常量里，扫描函数与 SQL
// 共用同一顺序，避免两处漂移。
//
// # 关于事务
//
// content 的三个仓储接口**都没有 InTx**，所以这里不使用 `txScope`。
// 状态变更是**单条** CAS UPDATE（`WHERE id = ? AND status = ?`），
// 天然原子，不需要把「读状态」与「写状态」拼进事务。
//
// # 关于软删
//
// `content_articles` 只有软删。列表/统计带 `deleted_at IS NULL`；详情
// `GetByID` **故意不过滤**，管理员要能看到已删文章（notification 域的
// `notice_reads` 也可能仍指向它）。公众端可见性由域服务二次判断。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/content"
)

// errContentAdapterNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errContentAdapterNotReady = errors.New(
	"adapter: content 仓储适配器未初始化（请用 NewContentArticleRepo / NewContentCategoryRepo / NewContentMediaRepo 构造）")

// contentStore 是三个适配器共用的连接与 Queries。
type contentStore struct {
	db *sql.DB
	q  *dbgen.Queries
}

// newContentStore 校验连接并派生 Queries。
func newContentStore(db *sql.DB) (*contentStore, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &contentStore{db: db, q: dbgen.New(db)}, nil
}

// ─────────────────────────────────────────────────────────────
// 文章
// ─────────────────────────────────────────────────────────────

// ContentArticleRepo 把 `dbgen.Queries` 适配成 `content.ArticleRepository`。
type ContentArticleRepo struct {
	contentStore
}

// NewContentArticleRepo 构造文章仓储适配器；nil DB 直接拒绝。
func NewContentArticleRepo(db *sql.DB) (*ContentArticleRepo, error) {
	store, err := newContentStore(db)
	if err != nil {
		return nil, err
	}
	return &ContentArticleRepo{contentStore: *store}, nil
}

// 编译期断言：适配器必须真的满足域仓储契约（漏方法在编译期就暴露）。
var _ content.ArticleRepository = (*ContentArticleRepo)(nil)

// Insert 新建文章并回填 ID；slug 冲突（MySQL 1062）翻译为 ErrArticleSlugTaken。
//
// created_at / updated_at 走列默认值，不在此赋值：DB 时钟是审计时间的唯一真源。
// 返回的 article 只回填 ID；需要 DB 生成的时刻请再调 GetByID。
func (r *ContentArticleRepo) Insert(ctx context.Context, article *content.Article) error {
	if r == nil || r.db == nil || r.q == nil {
		return errContentAdapterNotReady
	}
	if article == nil {
		return errors.New("adapter: 文章不能为 nil")
	}
	status, err := article.Status.DBValue()
	if err != nil {
		return fmt.Errorf("adapter: 文章状态无法落库: %w", err)
	}
	res, err := r.db.ExecContext(ctx, insertArticleSQL,
		string(article.Type),
		nullU64Arg(article.CategoryID),
		article.Title,
		article.Slug,
		nullStringArg(article.Summary),
		nullStringArg(article.Excerpt),
		article.Content,
		nullStringArg(article.CategoryName),
		nullStringArg(article.Keywords),
		nullStringArg(article.CoverImage),
		status,
		boolToUint8(article.IsPinned),
		boolToUint8(article.IsRecommended),
		article.SortOrder,
		article.ViewCount,
		nullTimeArg(article.RequireRereadAt),
		nullTimeArg(article.PublishAt),
		nullTimeArg(article.LastPublishedAt),
		nullU64Arg(article.CreatedBy),
		nullU64Arg(article.UpdatedBy),
		nullStringArg(article.Operator),
		nullStringArg(article.Remark),
		nullStringArg(article.TraceID),
	)
	if err != nil {
		// content_articles 上唯一的业务唯一键是 uk_slug；1062 只可能来自它。
		if isDuplicateKey(err) {
			return content.ErrArticleSlugTaken
		}
		return fmt.Errorf("adapter: 插入文章失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("adapter: 读取文章自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return fmt.Errorf("adapter: 插入文章后得到非法自增 ID %d", id)
	}
	article.ID = uint64(id)
	return nil
}

// GetByID 按主键读取（**不过滤 deleted_at**，管理端要能查看已删文章）。
func (r *ContentArticleRepo) GetByID(ctx context.Context, id uint64) (*content.Article, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdapterNotReady
	}
	row, err := r.q.GetArticleByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, content.ErrArticleNotFound
		}
		return nil, fmt.Errorf("adapter: 读取文章 %d 失败: %w", id, err)
	}
	return toArticle(&row)
}

// ListPublic 分页取公众端可见文章。
//
// 过滤条件与 CountPublic 逐字一致：`status = 1 AND deleted_at IS NULL AND
// (publish_at IS NULL OR publish_at <= now)`，可选 `category_id = ?`。
// `now` 由域服务传入，SQL 里不取 NOW()——计数与取页必须用同一时间点。
// 列表**不返回正文**（LONGTEXT），需要正文请走 GetByID。
func (r *ContentArticleRepo) ListPublic(ctx context.Context, contentType content.Type,
	categoryID *uint64, now time.Time, limit, offset int32) ([]content.Article, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdapterNotReady
	}
	var (
		rows *sql.Rows
		err  error
	)
	if categoryID != nil {
		rows, err = r.db.QueryContext(ctx, listPublicArticlesByCategorySQL,
			string(contentType), now, *categoryID, limit, offset)
	} else {
		rows, err = r.db.QueryContext(ctx, listPublicArticlesSQL,
			string(contentType), now, limit, offset)
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询公开文章失败: %w", err)
	}
	defer rows.Close()

	out := make([]content.Article, 0)
	for rows.Next() {
		row, scanErr := scanArticleListRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描公开文章行失败: %w", scanErr)
		}
		article, convErr := toArticle(&row)
		if convErr != nil {
			return nil, convErr
		}
		out = append(out, *article)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历公开文章结果集失败: %w", err)
	}
	return out, nil
}

// CountPublic 统计公开可见文章数；过滤条件必须与 ListPublic 完全一致。
func (r *ContentArticleRepo) CountPublic(ctx context.Context, contentType content.Type,
	categoryID *uint64, now time.Time) (int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return 0, errContentAdapterNotReady
	}
	var (
		row *sql.Row
	)
	if categoryID != nil {
		row = r.db.QueryRowContext(ctx, countPublicArticlesByCategorySQL,
			string(contentType), now, *categoryID)
	} else {
		row = r.db.QueryRowContext(ctx, countPublicArticlesSQL, string(contentType), now)
	}
	var total int64
	if err := row.Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计公开文章失败: %w", err)
	}
	return total, nil
}

// UpdateStatus 以 CAS 方式写回发布状态与两个发布时刻。
//
// **单条 UPDATE**：`WHERE id = ? AND status = ? AND deleted_at IS NULL`。
// 影响行数为 0 即视为并发冲突，返回 ErrArticleStatusConflict——调用方重试时
// 会读到最新状态。不静默当成功：两个管理员同时发布时，后提交者必须失败。
//
// 不使用生成的 UpdateArticleStatus：它只写 status，publish_at /
// last_published_at / updated_by 需要「在同一事务里补写」，而本域接口没有
// InTx；把三列合并进同一条 CAS UPDATE 才是真正原子的做法。
func (r *ContentArticleRepo) UpdateStatus(ctx context.Context, id uint64, from, to content.ArticleStatus,
	publishAt, lastPublishedAt *time.Time, actorID uint64) error {
	if r == nil || r.db == nil || r.q == nil {
		return errContentAdapterNotReady
	}
	fromDB, err := from.DBValue()
	if err != nil {
		return fmt.Errorf("adapter: 文章前置状态无法落库: %w", err)
	}
	toDB, err := to.DBValue()
	if err != nil {
		return fmt.Errorf("adapter: 文章目标状态无法落库: %w", err)
	}
	res, err := r.db.ExecContext(ctx, updateArticleStatusSQL,
		toDB,
		nullTimeArg(publishAt),
		nullTimeArg(lastPublishedAt),
		actorID,
		id,
		fromDB,
	)
	if err != nil {
		return fmt.Errorf("adapter: 更新文章 %d 发布状态失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取文章状态更新的影响行数失败: %w", err)
	}
	if affected == 0 {
		return content.ErrArticleStatusConflict
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 分类
// ─────────────────────────────────────────────────────────────

// ContentCategoryRepo 把 `dbgen.Queries` 适配成 `content.CategoryRepository`。
//
// 同一个实现同时满足 `content.CategoryReader`（文章服务的窄依赖）。
type ContentCategoryRepo struct {
	contentStore
}

// NewContentCategoryRepo 构造分类仓储适配器；nil DB 直接拒绝。
func NewContentCategoryRepo(db *sql.DB) (*ContentCategoryRepo, error) {
	store, err := newContentStore(db)
	if err != nil {
		return nil, err
	}
	return &ContentCategoryRepo{contentStore: *store}, nil
}

// 编译期断言：分类适配器同时满足完整仓储与文章服务的窄读取接口。
var (
	_ content.CategoryRepository = (*ContentCategoryRepo)(nil)
	_ content.CategoryReader     = (*ContentCategoryRepo)(nil)
)

// ListAll 返回全部分类（含禁用），不过滤 status：管理端要看到禁用分类，
// 已挂文章也仍引用它的名称快照。
//
// 当前迁移 000018 的 content_categories **没有 parent_id 列**，因此
// ParentID 一律为 nil，组装出的树退化为「每个分类都是根」。列上线后只需在
// 这里搬运原始 parent_id，树形组装仍由域服务负责。
func (r *ContentCategoryRepo) ListAll(ctx context.Context) ([]content.Category, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdapterNotReady
	}
	rows, err := r.q.ListCategories(ctx)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取文章分类失败: %w", err)
	}
	out := make([]content.Category, 0, len(rows))
	for i := range rows {
		category, convErr := toCategory(&rows[i])
		if convErr != nil {
			return nil, convErr
		}
		out = append(out, *category)
	}
	return out, nil
}

// GetByID 按主键读取分类；无行返回 ErrCategoryNotFound。
func (r *ContentCategoryRepo) GetByID(ctx context.Context, id uint64) (*content.Category, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdapterNotReady
	}
	row, err := r.q.GetCategoryByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, content.ErrCategoryNotFound
		}
		return nil, fmt.Errorf("adapter: 读取分类 %d 失败: %w", id, err)
	}
	return toCategory(&row)
}

// ─────────────────────────────────────────────────────────────
// 媒体库
// ─────────────────────────────────────────────────────────────

// ContentMediaRepo 把 `dbgen.Queries` 适配成 `content.MediaRepository`。
type ContentMediaRepo struct {
	contentStore
}

// NewContentMediaRepo 构造媒体仓储适配器；nil DB 直接拒绝。
func NewContentMediaRepo(db *sql.DB) (*ContentMediaRepo, error) {
	store, err := newContentStore(db)
	if err != nil {
		return nil, err
	}
	return &ContentMediaRepo{contentStore: *store}, nil
}

// 编译期断言：适配器必须满足媒体仓储契约。
var _ content.MediaRepository = (*ContentMediaRepo)(nil)

// Insert 新建媒体记录并回填 ID。
//
// `content_media_files` 没有业务唯一键（同一文件可重复登记成不同记录），
// 因此不做冲突翻译。created_at / updated_at 走列默认值。
func (r *ContentMediaRepo) Insert(ctx context.Context, file *content.MediaFile) error {
	if r == nil || r.db == nil || r.q == nil {
		return errContentAdapterNotReady
	}
	if file == nil {
		return errors.New("adapter: 媒体文件不能为 nil")
	}
	if file.SizeBytes < 0 {
		return fmt.Errorf("adapter: 媒体文件大小为负（%d 字节），拒绝落库", file.SizeBytes)
	}
	width, err := nullU32ToInt32(file.Width)
	if err != nil {
		return fmt.Errorf("adapter: 媒体宽度无法落库: %w", err)
	}
	height, err := nullU32ToInt32(file.Height)
	if err != nil {
		return fmt.Errorf("adapter: 媒体高度无法落库: %w", err)
	}
	res, err := r.q.InsertMediaFile(ctx, dbgen.InsertMediaFileParams{
		Filename:   file.Filename,
		Path:       file.Path,
		Url:        file.URL,
		MimeType:   nullString(file.MimeType),
		SizeBytes:  uint64(file.SizeBytes),
		Width:      width,
		Height:     height,
		GroupName:  string(file.Group),
		Disk:       string(file.Disk),
		ObjectKey:  nullString(file.ObjectKey),
		UploadedBy: file.UploadedBy,
	})
	if err != nil {
		return fmt.Errorf("adapter: 插入媒体记录失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("adapter: 读取媒体自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return fmt.Errorf("adapter: 插入媒体记录后得到非法自增 ID %d", id)
	}
	file.ID = uint64(id)
	return nil
}

// GetByID 按主键读取媒体记录；本表无软删，无行即不存在。
func (r *ContentMediaRepo) GetByID(ctx context.Context, id uint64) (*content.MediaFile, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdapterNotReady
	}
	row, err := r.q.GetMediaFileByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, content.ErrMediaFileNotFound
		}
		return nil, fmt.Errorf("adapter: 读取媒体文件 %d 失败: %w", id, err)
	}
	return toMediaFile(&row)
}

// List 按分组分页列出；group 为空表示不过滤分组。
//
// 排序 `created_at DESC, id DESC`：同一毫秒内按 ID 兜底，否则分页会漏行或重行。
// 生成的 ListMediaFiles 要求 group_name 必填，无法表达「不过滤」，故用两条
// 手写 SQL 分别覆盖两种情况（而不是 `? = ” OR group_name = ?`，后者会让
// group_name 索引失效）。
func (r *ContentMediaRepo) List(ctx context.Context, group content.MediaGroup, limit, offset int32) ([]content.MediaFile, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdapterNotReady
	}
	var (
		rows *sql.Rows
		err  error
	)
	if group == "" {
		rows, err = r.db.QueryContext(ctx, listMediaFilesSQL, limit, offset)
	} else {
		rows, err = r.db.QueryContext(ctx, listMediaFilesByGroupSQL, string(group), limit, offset)
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询媒体文件失败: %w", err)
	}
	defer rows.Close()

	out := make([]content.MediaFile, 0)
	for rows.Next() {
		row, scanErr := scanMediaRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描媒体行失败: %w", scanErr)
		}
		file, convErr := toMediaFile(&row)
		if convErr != nil {
			return nil, convErr
		}
		out = append(out, *file)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历媒体结果集失败: %w", err)
	}
	return out, nil
}

// Count 统计分组内记录数；过滤条件必须与 List 完全一致。
func (r *ContentMediaRepo) Count(ctx context.Context, group content.MediaGroup) (int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return 0, errContentAdapterNotReady
	}
	var (
		row *sql.Row
	)
	if group == "" {
		row = r.db.QueryRowContext(ctx, countMediaFilesSQL)
	} else {
		row = r.db.QueryRowContext(ctx, countMediaFilesByGroupSQL, string(group))
	}
	var total int64
	if err := row.Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计媒体文件失败: %w", err)
	}
	return total, nil
}

// FindByDigest 按内容指纹查重；无命中返回 (nil, nil)。
//
// # 为什么是全表扫描
//
// `content_media_files` 没有 digest 列，域模型的内容指纹由
// (disk, path, url, filename) 经 sha256 派生（见 MediaFile.Digest），
// 单向不可逆——无法把它翻译成 WHERE 条件。适配器只能按主键顺序扫描，
// 逐行重算指纹比对；为可重复返回同一行，按 `id ASC` 稳定遍历并在
// 首个命中处停止。
//
// 这是 schema 层面的缺口：要恢复索引性能需要新增 digest 列与唯一/普通索引，
// 属于迁移变更，不在本文件（只允许改 cmd/adapter）的范围内。
//
// 同时接受 Base64URL 与十六进制两种公开形式（域内 Digest/HexDigest）；
// 十六进制按大小写不敏感比较，Base64 区分大小写。
func (r *ContentMediaRepo) FindByDigest(ctx context.Context, digest string) (*content.MediaFile, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdapterNotReady
	}
	rows, err := r.db.QueryContext(ctx, findMediaFileByDigestSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 按指纹查询媒体失败: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		row, scanErr := scanMediaRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描媒体行失败: %w", scanErr)
		}
		file, convErr := toMediaFile(&row)
		if convErr != nil {
			return nil, convErr
		}
		if mediaDigestMatches(file, digest) {
			return file, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历媒体结果集失败: %w", err)
	}
	return nil, nil
}

// mediaDigestMatches 报告 file 的指纹是否等于 digest（Base64 或十六进制）。
func mediaDigestMatches(file *content.MediaFile, digest string) bool {
	if file == nil || digest == "" {
		return false
	}
	if file.Digest() == digest {
		return true
	}
	return strings.EqualFold(file.HexDigest(), digest)
}

// ─────────────────────────────────────────────────────────────
// SQL（手写补齐）
// ─────────────────────────────────────────────────────────────

// articleSelectColumns 是文章列表的列清单（**不含 content 正文**）。
//
// 列表只给摘要：LONGTEXT 正文按页拉取代价高，正文走 GetByID。
// scanArticleListRow 必须与本常量逐列同序。
const articleSelectColumns = `id, content_type, category_id, title, slug, summary, excerpt,
       category_name, keywords, cover_image, status, is_pinned, is_recommended,
       sort_order, view_count, require_reread_at, publish_at, last_published_at,
       created_by, updated_by, operator, remark, trace_id,
       created_at, updated_at, deleted_at`

const insertArticleSQL = `
INSERT INTO content_articles (
  content_type, category_id, title, slug, summary, excerpt, content,
  category_name, keywords, cover_image, status, is_pinned, is_recommended,
  sort_order, view_count, require_reread_at, publish_at, last_published_at,
  created_by, updated_by, operator, remark, trace_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// listPublicArticlesSQL 与 countPublicArticlesSQL 的 WHERE 必须逐字一致。
const listPublicArticlesSQL = `
SELECT ` + articleSelectColumns + `
FROM content_articles
WHERE content_type = ?
  AND status = 1
  AND deleted_at IS NULL
  AND (publish_at IS NULL OR publish_at <= ?)
ORDER BY is_pinned DESC, sort_order ASC, publish_at DESC, id DESC
LIMIT ? OFFSET ?`

const listPublicArticlesByCategorySQL = `
SELECT ` + articleSelectColumns + `
FROM content_articles
WHERE content_type = ?
  AND status = 1
  AND deleted_at IS NULL
  AND (publish_at IS NULL OR publish_at <= ?)
  AND category_id = ?
ORDER BY is_pinned DESC, sort_order ASC, publish_at DESC, id DESC
LIMIT ? OFFSET ?`

const countPublicArticlesSQL = `
SELECT COUNT(*)
FROM content_articles
WHERE content_type = ?
  AND status = 1
  AND deleted_at IS NULL
  AND (publish_at IS NULL OR publish_at <= ?)`

const countPublicArticlesByCategorySQL = `
SELECT COUNT(*)
FROM content_articles
WHERE content_type = ?
  AND status = 1
  AND deleted_at IS NULL
  AND (publish_at IS NULL OR publish_at <= ?)
  AND category_id = ?`

// updateArticleStatusSQL 是单条 CAS：状态、两个发布时刻与操作人一起写回。
const updateArticleStatusSQL = `
UPDATE content_articles
SET status = ?,
    publish_at = ?,
    last_published_at = ?,
    updated_by = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ?
  AND status = ?
  AND deleted_at IS NULL`

// mediaSelectColumns 是媒体行的列清单；scanMediaRow 必须与之逐列同序。
const mediaSelectColumns = `id, filename, path, url, mime_type, size_bytes, width, height,
       group_name, disk, object_key, uploaded_by, created_at, updated_at`

// 两条列表 SQL 的排序与索引口径一致：最新上传在前，同一毫秒按 ID 兜底。
const listMediaFilesSQL = `
SELECT ` + mediaSelectColumns + `
FROM content_media_files
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`

const listMediaFilesByGroupSQL = `
SELECT ` + mediaSelectColumns + `
FROM content_media_files
WHERE group_name = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`

const countMediaFilesSQL = `SELECT COUNT(*) FROM content_media_files`

const countMediaFilesByGroupSQL = `
SELECT COUNT(*)
FROM content_media_files
WHERE group_name = ?`

// findMediaFileByDigestSQL 无 WHERE：指纹不可逆，只能全表顺序扫描比对。
const findMediaFileByDigestSQL = `
SELECT ` + mediaSelectColumns + `
FROM content_media_files
ORDER BY id ASC`

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// toArticle 把 sqlc 行转成域模型；只搬运，不做业务判断。
//
// 类型/状态列的非法值（如 ETL 绕过 CHECK 约束写入的 3）报错而不是猜一个
// 默认值：把已下线文章当成草稿会让它从站点「凭空消失」且无人收到信号。
func toArticle(row *dbgen.ContentArticle) (*content.Article, error) {
	if row == nil {
		return nil, errors.New("adapter: 文章行为 nil")
	}
	contentType, err := content.TypeFromDB(row.ContentType)
	if err != nil {
		return nil, fmt.Errorf("adapter: 文章 %d 的内容类型无法解析: %w", row.ID, err)
	}
	status, err := content.ArticleStatusFromDB(row.Status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 文章 %d 的发布状态无法解析: %w", row.ID, err)
	}
	categoryID, err := nullUint64(row.CategoryID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 文章 %d: %w", row.ID, err)
	}
	createdBy, err := nullUint64(row.CreatedBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 文章 %d: %w", row.ID, err)
	}
	updatedBy, err := nullUint64(row.UpdatedBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 文章 %d: %w", row.ID, err)
	}
	return &content.Article{
		ID:              row.ID,
		Type:            contentType,
		CategoryID:      categoryID,
		Title:           row.Title,
		Slug:            row.Slug,
		Summary:         nullStringPtr(row.Summary),
		Excerpt:         nullStringPtr(row.Excerpt),
		Content:         row.Content,
		CategoryName:    nullStringPtr(row.CategoryName),
		Keywords:        nullStringPtr(row.Keywords),
		CoverImage:      nullStringPtr(row.CoverImage),
		Status:          status,
		IsPinned:        row.IsPinned != 0,
		IsRecommended:   row.IsRecommended != 0,
		SortOrder:       row.SortOrder,
		ViewCount:       row.ViewCount,
		RequireRereadAt: nullTimePtr(row.RequireRereadAt),
		PublishAt:       nullTimePtr(row.PublishAt),
		LastPublishedAt: nullTimePtr(row.LastPublishedAt),
		CreatedBy:       createdBy,
		UpdatedBy:       updatedBy,
		Operator:        nullStringPtr(row.Operator),
		Remark:          nullStringPtr(row.Remark),
		TraceID:         nullStringPtr(row.TraceID),
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
		DeletedAt:       nullTimePtr(row.DeletedAt),
	}, nil
}

// toCategory 把分类行转成域模型。
//
// ParentID 恒为 nil：当前迁移没有 parent_id 列（见 ListAll 注释）。
func toCategory(row *dbgen.ContentCategory) (*content.Category, error) {
	if row == nil {
		return nil, errors.New("adapter: 分类行为 nil")
	}
	contentType, err := content.TypeFromDB(row.ContentType)
	if err != nil {
		return nil, fmt.Errorf("adapter: 分类 %d 的内容类型无法解析: %w", row.ID, err)
	}
	status, err := content.CategoryStatusFromDB(row.Status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 分类 %d 的启用状态无法解析: %w", row.ID, err)
	}
	createdBy, err := nullUint64(row.CreatedBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 分类 %d: %w", row.ID, err)
	}
	updatedBy, err := nullUint64(row.UpdatedBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 分类 %d: %w", row.ID, err)
	}
	return &content.Category{
		ID:          row.ID,
		Type:        contentType,
		Name:        row.Name,
		Slug:        row.Slug,
		Description: nullStringPtr(row.Description),
		Status:      status,
		SortOrder:   row.SortOrder,
		CreatedBy:   createdBy,
		UpdatedBy:   updatedBy,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
		ParentID:    nil,
	}, nil
}

// toMediaFile 把媒体行转成域模型。
//
// size_bytes 是文件字节数（非金额），原样搬运；DB 列是 BIGINT UNSIGNED，
// 超过 int64 上限属于数据异常（域模型用 int64 表达），显式报错而不是回绕成负数。
func toMediaFile(row *dbgen.ContentMediaFile) (*content.MediaFile, error) {
	if row == nil {
		return nil, errors.New("adapter: 媒体行为 nil")
	}
	if row.SizeBytes > math.MaxInt64 {
		return nil, fmt.Errorf("adapter: 媒体 %d 的 size_bytes=%d 超出 int64 上限，数据异常",
			row.ID, row.SizeBytes)
	}
	width, err := nullUint32(row.Width)
	if err != nil {
		return nil, fmt.Errorf("adapter: 媒体 %d: %w", row.ID, err)
	}
	height, err := nullUint32(row.Height)
	if err != nil {
		return nil, fmt.Errorf("adapter: 媒体 %d: %w", row.ID, err)
	}
	return &content.MediaFile{
		ID:         row.ID,
		Filename:   row.Filename,
		Path:       row.Path,
		URL:        row.Url,
		MimeType:   nullStringPtr(row.MimeType),
		SizeBytes:  int64(row.SizeBytes),
		Width:      width,
		Height:     height,
		Group:      content.MediaGroup(row.GroupName),
		Disk:       content.MediaDisk(row.Disk),
		ObjectKey:  nullStringPtr(row.ObjectKey),
		UploadedBy: row.UploadedBy,
		CreatedAt:  row.CreatedAt,
		UpdatedAt:  row.UpdatedAt,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 扫描与类型搬运工具
// ─────────────────────────────────────────────────────────────

// scanArticleListRow 按 articleSelectColumns 的列序扫描一行。
func scanArticleListRow(rows *sql.Rows) (dbgen.ContentArticle, error) {
	var row dbgen.ContentArticle
	err := rows.Scan(
		&row.ID,
		&row.ContentType,
		&row.CategoryID,
		&row.Title,
		&row.Slug,
		&row.Summary,
		&row.Excerpt,
		&row.CategoryName,
		&row.Keywords,
		&row.CoverImage,
		&row.Status,
		&row.IsPinned,
		&row.IsRecommended,
		&row.SortOrder,
		&row.ViewCount,
		&row.RequireRereadAt,
		&row.PublishAt,
		&row.LastPublishedAt,
		&row.CreatedBy,
		&row.UpdatedBy,
		&row.Operator,
		&row.Remark,
		&row.TraceID,
		&row.CreatedAt,
		&row.UpdatedAt,
		&row.DeletedAt,
	)
	return row, err
}

// scanMediaRow 按 mediaSelectColumns 的列序扫描一行。
func scanMediaRow(rows *sql.Rows) (dbgen.ContentMediaFile, error) {
	var row dbgen.ContentMediaFile
	err := rows.Scan(
		&row.ID,
		&row.Filename,
		&row.Path,
		&row.Url,
		&row.MimeType,
		&row.SizeBytes,
		&row.Width,
		&row.Height,
		&row.GroupName,
		&row.Disk,
		&row.ObjectKey,
		&row.UploadedBy,
		&row.CreatedAt,
		&row.UpdatedAt,
	)
	return row, err
}

// nullStringPtr 把 sql.NullString 转为 *string（NULL 保持 nil）。
func nullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	value := v.String
	return &value
}

// nullTimePtr 把 sql.NullTime 转为 *time.Time（DATETIME(3) 已由 sqlc 生成为
// time.Time；NULL 语义与零值时刻不同，迁移不得把 NULL 伪造成某个时刻）。
func nullTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	value := v.Time
	return &value
}

// nullUint64 把可空 BIGINT UNSIGNED 转为 *uint64；负值属于数据异常。
func nullUint64(v sql.NullInt64) (*uint64, error) {
	if !v.Valid {
		return nil, nil
	}
	if v.Int64 < 0 {
		return nil, fmt.Errorf("adapter: 无符号整数列出现负值 %d，数据异常", v.Int64)
	}
	value := uint64(v.Int64)
	return &value, nil
}

// nullUint32 把可空 INT UNSIGNED 转为 *uint32；负值属于数据异常。
func nullUint32(v sql.NullInt32) (*uint32, error) {
	if !v.Valid {
		return nil, nil
	}
	if v.Int32 < 0 {
		return nil, fmt.Errorf("adapter: 无符号整数列出现负值 %d，数据异常", v.Int32)
	}
	value := uint32(v.Int32)
	return &value, nil
}

// nullU32ToInt32 把 *uint32 转成 sql.NullInt32；超过 int32 上限无法表达。
func nullU32ToInt32(v *uint32) (sql.NullInt32, error) {
	if v == nil {
		return sql.NullInt32{}, nil
	}
	if *v > math.MaxInt32 {
		return sql.NullInt32{}, fmt.Errorf("adapter: 值 %d 超出 INT 上限", *v)
	}
	return sql.NullInt32{Int32: int32(*v), Valid: true}, nil
}

// nullString 把 *string 转成 sql.NullString（nil → NULL）。
func nullString(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *v, Valid: true}
}

// nullStringArg 把 *string 转成 INSERT 参数（nil → SQL NULL）。
func nullStringArg(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

// nullTimeArg 把 *time.Time 转成 INSERT/UPDATE 参数（nil → SQL NULL）。
func nullTimeArg(v *time.Time) any {
	if v == nil {
		return nil
	}
	return *v
}

// nullU64Arg 把 *uint64 转成 INSERT 参数（nil → SQL NULL）。
func nullU64Arg(v *uint64) any {
	if v == nil {
		return nil
	}
	return *v
}

// boolToUint8 把域模型的布尔标记转成 TINYINT（0/1）。
func boolToUint8(v bool) uint8 {
	if v {
		return 1
	}
	return 0
}

// isDuplicateKey 报告错误是否为 MySQL 唯一键冲突（1062）。
func isDuplicateKey(err error) bool {
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == 1062
}
