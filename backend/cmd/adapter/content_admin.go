package adapter

// content 域管理端读/写与公开 slug 读取的适配器。
//
// # 三个接口，一个结构体
//
// `internal/content/http.go` 声明了三个消费方接口（同一先例见 catalog 的
// AdminProductLister）：
//
//	PublicArticleBySlugReader  公开端按 slug 读取（实现必须已做可见性判定）
//	AdminArticleLister         管理端列表（含草稿 / 下线 / 已软删）
//	ArticleUpdater             管理端修改（输入校验与 slug 冲突翻译在实现侧）
//
// 它们的依赖完全相同（一个 `*sql.DB` 与 `dbgen.Queries`），且 `NewHandler`
// 要求三项同时非 nil——拆成三个构造函数只会让装配层多两次 nil 判断。
//
// # 为什么与 content.go 分开
//
// `content.go` 里的 `ContentArticleRepo` 实现的是**仓储契约**（ArticleRepository），
// 由域服务消费；本文件实现的是 **HTTP 层消费方契约**，语义不同：例如前者
// `GetByID` 允许已软删文章，而后者 `GetPublicBySlug` 必须同时过滤软删、
// published 与定时发布。把两组方法塞进同一个类型，会让「这个 Get 到底过不过滤
// 可见性」取决于调用方点进了哪个方法名——那正是接口文档反复强调要避免的。
//
// # 软删与可见性
//
// 公开路径的可见性**由 SQL 一次性判定**（status=1 AND deleted_at IS NULL AND
// publish_at <= now）。三条不可见原因在适配器里统一翻译成 `ErrArticleNotFound`：
// 对外状态码出现差异就是存在性探测器（见 internal/content/article.go 文件头）。
//
// 管理端修改带 `status` CAS 前置：避免「改内容」与「发布/下线」两条并发路径
// 互相把对方的修改抹掉，且两边都返回 200。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/content"
	"caiwu/reconstruction/internal/platform/errs"
)

// errContentAdminNotReady 表示零值适配器调用任何方法。
var errContentAdminNotReady = errors.New(
	"adapter: content 管理端适配器未初始化（请用 NewContentAdminRepo 构造）")

// contentLikeEscapeChar 是 LIKE 的显式转义符。
//
// 不用反斜杠：`NO_BACKSLASH_ESCAPES` 模式下反斜杠不是转义符，`ESCAPE '\'`
// 本身会解析失败。`!` 在两种模式下都是普通字符，行为确定（与 upstream 查询
// 的选择一致）。
const contentLikeEscapeChar = "!"

// contentAdminDefaultPageSize / contentAdminMaxPageSize 与 httpx 的分页约定一致。
const (
	contentAdminDefaultPageSize int32 = 20
	contentAdminMaxPageSize     int32 = 100
)

// ContentAdminRepo 同时实现 content 的三个 HTTP 层消费方契约。
type ContentAdminRepo struct {
	db *sql.DB
	q  *dbgen.Queries
	// now 可在测试中替换；生产由构造函数设为 time.Now。
	//
	// 公开读取必须由服务端决定「现在」：客户端传入的时间可以让定时发布的
	// 文章提前可见，也可以让强制复读时间永远不到点。
	now func() time.Time
}

// NewContentAdminRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewContentAdminRepo(db *sql.DB) (*ContentAdminRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ContentAdminRepo{db: db, q: dbgen.New(db), now: time.Now}, nil
}

// 编译期断言：三个消费方契约都必须真的满足（漏方法在编译期就暴露）。
var (
	_ content.PublicArticleBySlugReader = (*ContentAdminRepo)(nil)
	_ content.AdminArticleLister        = (*ContentAdminRepo)(nil)
	_ content.ArticleUpdater            = (*ContentAdminRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 公开端：按 slug 读取
// ─────────────────────────────────────────────────────────────

// GetPublicBySlug 按 slug 读取公众端可见的文章。
//
// 可见性由生成查询 `GetArticleBySlugPublic` 一次判定；无行时返回
// `ErrArticleNotFound`，**不带任何区分原因的信息**——草稿、已下线、已软删、
// 定时未到点在外层都是同一个 404。
func (r *ContentAdminRepo) GetPublicBySlug(ctx context.Context, slug string) (*content.Article, error) {
	if r == nil || r.db == nil || r.q == nil || r.now == nil {
		return nil, errContentAdminNotReady
	}
	if strings.TrimSpace(slug) == "" {
		// 空 slug 不可能命中任何行；先拒绝可以少一次无效查询，也让调用方
		// 拿到的是「参数错误」而不是「文章不存在」。
		return nil, errs.New(errs.CodePLTValidationFailed, "文章 slug 不能为空")
	}
	row, err := r.q.GetArticleBySlugPublic(ctx, dbgen.GetArticleBySlugPublicParams{
		Slug: slug,
		// 与取页使用同一时刻语义：NULL 表示「未设置发布时间」，视为已可见。
		PublishAt: sql.NullTime{Time: r.now(), Valid: true},
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, content.ErrArticleNotFound
		}
		return nil, fmt.Errorf("adapter: 按 slug 读取公开文章失败: %w", err)
	}
	return toArticle(&row)
}

// ─────────────────────────────────────────────────────────────
// 管理端：列表
// ─────────────────────────────────────────────────────────────

// ListAdmin 分页列出文章（含草稿 / 下线；IncludeDeleted 打开时含已软删）。
//
// 过滤条件**逐项应用**，任一条件为 nil/空表示不过滤。keyword 走 LIKE 前先转义
// 通配符：用户输入的 `%` / `_` 若不转义，一次搜索会变成全表匹配，既是性能问题
// 也是「搜索框看起来没用」的体验问题。
func (r *ContentAdminRepo) ListAdmin(ctx context.Context, q content.AdminArticleQuery) ([]content.Article, int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, 0, errContentAdminNotReady
	}
	lim, off, err := contentAdminPageArgs(q.Page, q.PageSize)
	if err != nil {
		return nil, 0, err
	}
	params, err := contentAdminListParams(q, lim, off)
	if err != nil {
		return nil, 0, err
	}

	total, err := r.q.CountArticlesForAdmin(ctx, dbgen.CountArticlesForAdminParams{
		IncludeDeleted: params.IncludeDeleted,
		ContentType:    params.ContentType,
		Status:         params.Status,
		CategoryID:     params.CategoryID,
		Keyword:        params.Keyword,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计管理端文章失败: %w", err)
	}
	if total == 0 {
		return []content.Article{}, 0, nil
	}

	rows, err := r.q.ListArticlesForAdmin(ctx, params)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询管理端文章失败: %w", err)
	}
	out := make([]content.Article, 0, len(rows))
	for i := range rows {
		article, convErr := contentArticleFromAdminRow(&rows[i])
		if convErr != nil {
			return nil, 0, convErr
		}
		out = append(out, *article)
	}
	return out, total, nil
}

// contentAdminListParams 把域查询条件翻译成生成查询的参数。
//
// 计数与列表共用同一份参数：两处各拼一次，只要有一处漏传（例如忘了 IncludeDeleted），
// 分页就会表现成「最后一页之后仍显示有数据」。
func contentAdminListParams(q content.AdminArticleQuery, lim, off int32) (dbgen.ListArticlesForAdminParams, error) {
	params := dbgen.ListArticlesForAdminParams{
		IncludeDeleted: 0,
		Limit:          lim,
		Offset:         off,
	}
	if q.IncludeDeleted {
		params.IncludeDeleted = 1
	}
	if q.Kind != nil {
		if !q.Kind.Valid() {
			return dbgen.ListArticlesForAdminParams{}, errs.Newf(
				errs.CodePLTValidationFailed, "内容类型非法：%q（只允许 notice/help）", string(*q.Kind))
		}
		params.ContentType = sql.NullString{String: string(*q.Kind), Valid: true}
	}
	if q.Status != nil {
		dbVal, err := q.Status.DBValue()
		if err != nil {
			return dbgen.ListArticlesForAdminParams{}, err
		}
		params.Status = sql.NullInt16{Int16: int16(dbVal), Valid: true}
	}
	if q.CategoryID != nil {
		if *q.CategoryID > math.MaxInt64 {
			return dbgen.ListArticlesForAdminParams{}, errs.Newf(
				errs.CodePLTValidationFailed, "分类 ID %d 超出经营范围", *q.CategoryID)
		}
		params.CategoryID = sql.NullInt64{Int64: int64(*q.CategoryID), Valid: true}
	}
	if keyword := strings.TrimSpace(q.Keyword); keyword != "" {
		params.Keyword = sql.NullString{
			String: "%" + contentEscapeLike(keyword) + "%",
			Valid:  true,
		}
	}
	return params, nil
}

// contentEscapeLike 转义 LIKE 通配符，使关键字按字面量匹配。
//
// 顺序要紧：先转义转义符自身，再转义 `%` 与 `_`，否则会产生二次转义。
func contentEscapeLike(s string) string {
	return strings.NewReplacer(
		contentLikeEscapeChar, contentLikeEscapeChar+contentLikeEscapeChar,
		"%", contentLikeEscapeChar+"%",
		"_", contentLikeEscapeChar+"_",
	).Replace(s)
}

// contentArticleFromAdminRow 把管理端列表行搬成域模型。
//
// 列表查询不取正文（LONGTEXT），因此 Content 为空串——调用方需要正文时应改走
// GetForAdmin。枚举字段走各自的 FromDB：非法值必须报错，默默当成草稿会让一篇
// 线上公告「凭空消失」且无人收到信号。
func contentArticleFromAdminRow(row *dbgen.ListArticlesForAdminRow) (*content.Article, error) {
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

// ─────────────────────────────────────────────────────────────
// 管理端：修改
// ─────────────────────────────────────────────────────────────

// Update 全量替换文章的可编辑字段，并以**读取到的当前状态**为 CAS 前置条件。
//
// 流程：校验输入 → 读当前行（判存在 + 取状态）→ 校验分类归属 → CAS 写回 →
// 回读返回。CAS 失败（影响行数 0）返回 `ErrArticleStatusConflict`，调用方重试
// 时会读到最新状态；**不静默当成功**：两个管理员同时操作时后提交者必须失败。
//
// 分类归属在这里校验（而不只是交给外键）：外键只保证「分类存在」，不保证
// 「类型一致」。公告文章挂到帮助分类下，会让两个列表页都「正常渲染」却互相看不到。
func (r *ContentAdminRepo) Update(ctx context.Context, id uint64, in *content.ArticleInput, actorID uint64) (*content.Article, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errContentAdminNotReady
	}
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "文章修改的输入不能为 nil")
	}
	if actorID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"操作人 actorID 不能为 0（审计必须能定位到具体管理员）")
	}
	// actorID 是本次请求的审计主体；输入里的 ActorID 可能是调用方漏填的旧值，
	// 这里强制以参数为准，避免 updated_by 写进一个不可追溯的 0。
	in.ActorID = actorID
	if err := in.Validate(); err != nil {
		return nil, err
	}

	current, err := r.q.GetArticleByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, content.ErrArticleNotFound
		}
		return nil, fmt.Errorf("adapter: 读取待修改文章 %d 失败: %w", id, err)
	}
	if current.DeletedAt.Valid {
		// 已软删文章不允许编辑（恢复走单独流程）；对外与「不存在」同形。
		return nil, content.ErrArticleNotFound
	}

	categoryName, err := r.resolveCategorySnapshot(ctx, in)
	if err != nil {
		return nil, err
	}
	contentType, err := stringOfType(in.Type)
	if err != nil {
		return nil, err
	}
	// actorID 已在入口校验非 0；这里再守住 int64 上限，避免把超大 ID 截断后
	// 写进 updated_by（审计列写错人比写空更糟）。
	if actorID > math.MaxInt64 {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "操作人 ID %d 超出可表达范围", actorID)
	}

	res, err := r.q.UpdateArticle(ctx, dbgen.UpdateArticleParams{
		ContentType:     contentType,
		CategoryID:      nullU64ArgToNullInt64(in.CategoryID),
		CategoryName:    nullStringToNull(categoryName),
		Title:           in.Title,
		Slug:            in.Slug,
		Summary:         nullStringToNull(in.Summary),
		Content:         in.Content,
		Keywords:        nullStringToNull(in.Keywords),
		CoverImage:      nullStringToNull(in.CoverImage),
		IsPinned:        boolToUint8(in.IsPinned),
		IsRecommended:   boolToUint8(in.IsRecommended),
		SortOrder:       in.SortOrder,
		RequireRereadAt: nullTimeToNull(in.RequireRereadAt),
		// publish_at 属于「全量替换」的可编辑字段（可选标量没有「未提供」语义，
		// nil 即 NULL）。不传会让请求体里明确携带的定时发布时间被静默丢弃，
		// 管理员看到的是「保存成功但发布时间没变」。
		// last_published_at 仍不在此写：那是发布审计时刻，只由状态机刷新。
		PublishAt: nullTimeToNull(in.PublishAt),
		Operator:  nullStringToNull(in.Operator),
		Remark:    nullStringToNull(in.Remark),
		UpdatedBy: sql.NullInt64{Int64: int64(actorID), Valid: true},
		ID:        id,
		// CAS：只有状态仍是「读到的那个」时才写，避免与发布/下线互相覆盖。
		ExpectedStatus: current.Status,
	})
	if err != nil {
		if isDuplicateKey(err) {
			return nil, content.ErrArticleSlugTaken
		}
		return nil, fmt.Errorf("adapter: 更新文章 %d 失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取文章 %d 更新的影响行数失败: %w", id, err)
	}
	if affected == 0 {
		// **MySQL 默认返回「变更行数」而不是「匹配行数」**：一次没有实际改动的
		// 保存（内容与库里完全一致，且落在同一个 DATETIME(3) 毫秒内）也会得到 0。
		// 直接报「并发冲突」会把「我点了保存但没改东西」变成 422，用户无从纠正。
		// 因此回读一次区分三种情况：
		//   - 行不存在 / 已软删 → 文章不存在（与「不可见」同形）；
		//   - 状态已被他人改动 → 真正的 CAS 冲突；
		//   - 状态未变且行仍在 → 本次是空改动，按成功返回当前行。
		latest, readErr := r.q.GetArticleByID(ctx, id)
		if readErr != nil {
			if errors.Is(readErr, sql.ErrNoRows) {
				return nil, content.ErrArticleNotFound
			}
			return nil, fmt.Errorf("adapter: 回读文章 %d 失败: %w", id, readErr)
		}
		if latest.DeletedAt.Valid {
			return nil, content.ErrArticleNotFound
		}
		if latest.Status != current.Status {
			return nil, content.ErrArticleStatusConflict
		}
		return toArticle(&latest)
	}

	// 回读：返回值必须反映刚写入的内容与 DB 生成的 updated_at。
	fresh, err := r.q.GetArticleByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 回读更新后的文章 %d 失败: %w", id, err)
	}
	return toArticle(&fresh)
}

// resolveCategorySnapshot 校验分类归属并返回名称快照。
//
// 无分类时返回 nil（分类可空）。分类不存在或类型不符返回 422：客户端要改的是
// 分类 ID，而不是去翻别的文章。
func (r *ContentAdminRepo) resolveCategorySnapshot(ctx context.Context, in *content.ArticleInput) (*string, error) {
	if in.CategoryID == nil {
		return nil, nil
	}
	category, err := r.q.GetCategoryByID(ctx, *in.CategoryID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"分类 %d 不存在，不能作为文章归属", *in.CategoryID)
		}
		return nil, fmt.Errorf("adapter: 读取分类 %d 失败: %w", *in.CategoryID, err)
	}
	if category.ContentType != string(in.Type) {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"分类 %d 属于 %s，不能挂载 %s 文章（跨内容类型归属会让两个列表页都错）",
			*in.CategoryID, category.ContentType, string(in.Type))
	}
	name := category.Name
	return &name, nil
}

// stringOfType 把内容类型转成落库字符串，非法值报 422。
func stringOfType(t content.Type) (string, error) {
	if !t.Valid() {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"内容类型非法：%q（只允许 notice/help）", string(t))
	}
	return string(t), nil
}

// contentAdminPageArgs 把 1-based 的 Page/PageSize 收敛成 SQL 的 LIMIT/OFFSET。
//
// 非法分页按归一化处理（翻到越界页应看到空列表而不是参数错误页），
// 但换算结果溢出 int32 必须报错：静默截断会回到前面的页，误以为在翻第一页。
func contentAdminPageArgs(page, pageSize int32) (lim, off int32, err error) {
	if pageSize <= 0 {
		pageSize = contentAdminDefaultPageSize
	}
	if pageSize > contentAdminMaxPageSize {
		pageSize = contentAdminMaxPageSize
	}
	if page <= 0 {
		page = 1
	}
	// **先在 int32 内做除法守卫**，再在 int32 内相乘：
	// `(page-1)*pageSize` 用 int64 算再转回来会被 gosec G115 判定为可能截断，
	// 而先比 `page-1 <= MaxInt32/pageSize` 就能静态证明乘积不溢出。
	// 超界说明「翻过头」到连偏移都无法表达，必须报错而不是回到前面的页。
	if page-1 > math.MaxInt32/pageSize {
		return 0, 0, fmt.Errorf("adapter: 文章分页偏移量溢出 int32（page=%d, page_size=%d）", page, pageSize)
	}
	off = (page - 1) * pageSize
	return pageSize, off, nil
}

// nullU64ArgToNullInt64 把可空 ID 转成 sql.NullInt64（nil → NULL）。
func nullU64ArgToNullInt64(v *uint64) sql.NullInt64 {
	if v == nil || *v > math.MaxInt64 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

// nullStringToNull 把 *string 转成 sql.NullString（nil → NULL）。
func nullStringToNull(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *v, Valid: true}
}

// nullTimeToNull 把 *time.Time 转成 sql.NullTime（nil → NULL）。
func nullTimeToNull(v *time.Time) sql.NullTime {
	if v == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *v, Valid: true}
}

// ── 内容概览（adminGetContentSummary）────────────────────────────────────

// contentSummarySQL 一次查出五个计数。
//
// 用条件聚合而不是五次独立 COUNT：五次查询要往返五趟，且各次之间可能跨过
// 一次发布动作，得到互相矛盾的快照。单条语句在同一个读视图里完成。
//
// `deleted_at IS NULL` 只作用于「总数」与「已发布/草稿/置顶」四项：
// 已软删的文章不应计入任何一项（旧后台的 Eloquent 默认作用域同样过滤软删）。
//
// 列名与取值的**真源是表结构**（000018_content.up.sql）：
//
//	类型列叫 `content_type`（取值 notice / help），**不是** `kind`；
//	状态列 `status` 是 TINYINT（0 草稿 / 1 已发布 / 2 已下线），**不是**字符串。
//
// 与领域模型 `ArticleStatus` 的字符串枚举不同——那是 Go 侧的表示，
// 落库仍是整型。写错任何一处，计数都会恒为 0 且不报错。
const contentSummarySQL = `
SELECT
  COALESCE(SUM(CASE WHEN content_type = 'notice' THEN 1 ELSE 0 END), 0) AS notices_total,
  COALESCE(SUM(CASE WHEN content_type = 'help'   THEN 1 ELSE 0 END), 0) AS helps_total,
  COALESCE(SUM(CASE WHEN status = 1 THEN 1 ELSE 0 END), 0) AS published_total,
  COALESCE(SUM(CASE WHEN status = 0 THEN 1 ELSE 0 END), 0) AS draft_total,
  COALESCE(SUM(CASE WHEN is_pinned = 1 THEN 1 ELSE 0 END), 0) AS pinned_total
FROM content_articles
WHERE deleted_at IS NULL`

// ContentSummary 实现 content.AdminContentSummarizer。
func (r *ContentAdminRepo) ContentSummary(ctx context.Context) (content.AdminContentSummary, error) {
	if r == nil || r.db == nil || r.q == nil {
		return content.AdminContentSummary{}, errContentAdminNotReady
	}
	var out content.AdminContentSummary
	err := r.db.QueryRowContext(ctx, contentSummarySQL).Scan(
		&out.NoticesTotal, &out.HelpsTotal,
		&out.PublishedTotal, &out.DraftTotal, &out.PinnedTotal,
	)
	if err != nil {
		return content.AdminContentSummary{}, fmt.Errorf("adapter: 统计内容概览失败: %w", err)
	}
	return out, nil
}
