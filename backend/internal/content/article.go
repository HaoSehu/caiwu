package content

// 文章服务：创建（草稿）/ 发布状态机 / 公开与管理端读取。
//
// # 为什么读路径也要再过滤一次软删与可见性
//
// 仓储接口已经把 `deleted_at IS NULL` 与 `status = 1` 写进契约，但适配器
// 是人写的：漏一个 WHERE 就会让草稿或已删文章出现在站点列表里，而站点是
// 匿名可访问的——一次泄漏无法收回。服务层保留二次过滤的代价是几行循环，
// 收益是「适配器写错时宁可少一条、绝不多一条」。
//
// # 为什么公开读取必须把「不存在」「未发布」「已删除」报成同一个 404
//
// 三种情况给不同状态码（404/403/410）等于提供一个存在性探测器：
// 攻击者可以按 ID 扫描，枚举出草稿标题对应的 ID 区间，再结合运营节奏
// 推测未发布内容。统一 404 是刻意的反枚举设计，不是偷懒。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ArticleRepository 是文章持久化的契约。
//
// 适配器必须实现的语义（写进接口，而不是留给每个调用方记住）：
//   - `GetByID` 返回**任何**未物理删除的行，包括 `deleted_at` 非 NULL 的
//     已软删文章：管理端审计与 notification 域的已读记录仍需读到它。
//     无行时返回 `ErrArticleNotFound`，不要返回 `(nil, nil)`。
//   - `ListPublic` / `CountPublic` 只返回 `deleted_at IS NULL AND status = 1
//     AND (publish_at IS NULL OR publish_at <= now)` 的行。`now` 由服务层
//     传入而不是在 SQL 里取 `NOW()`：两个查询（计数与取页）必须用同一个
//     时间点，否则边界附近的文章会让「共 N 篇」与「本页内容」自相矛盾。
//   - `ListPublic` 排序 `is_pinned DESC, sort_order ASC, publish_at DESC, id DESC`。
//     置顶优先、其次人工排序、再按发布时间倒序、最后 ID 兜底（发布时间可
//     重复，没有兜底键时两次刷新的相对顺序会变）。
//   - `UpdateStatus` 是 **CAS**：仅当库里当前状态仍等于 `from` 时更新，
//     影响行数为 0 时返回 `ErrArticleStatusConflict`。两个管理员同时操作
//     同一篇文章时，后提交者必须失败而不是静默覆盖。
type ArticleRepository interface {
	// Insert 新建文章并回填 ID；slug 冲突时返回 ErrArticleSlugTaken。
	Insert(ctx context.Context, article *Article) error
	// GetByID 按主键读取（含已软删），无行返回 ErrArticleNotFound。
	GetByID(ctx context.Context, id uint64) (*Article, error)
	// ListPublic 分页取公开可见文章；categoryID 为 nil 表示不按分类过滤。
	ListPublic(ctx context.Context, contentType Type, categoryID *uint64,
		now time.Time, limit, offset int32) ([]Article, error)
	// CountPublic 统计公开可见文章数（过滤条件必须与 ListPublic 完全一致）。
	CountPublic(ctx context.Context, contentType Type, categoryID *uint64,
		now time.Time) (int64, error)
	// UpdateStatus 以 CAS 方式写回发布状态与两个发布时刻。
	UpdateStatus(ctx context.Context, id uint64, from, to ArticleStatus,
		publishAt, lastPublishedAt *time.Time, actorID uint64) error
}

// CategoryReader 是文章服务对分类读取的最小依赖。
//
// 只定义「读一个分类」，而不是把整个 CategoryRepository 塞进来：
// 文章服务只关心「分类是否存在、类型是否匹配」，不需要列表与树。
// 接口越窄，单测替身越简单，也不会诱使本服务去组装分类树。
type CategoryReader interface {
	// GetByID 按主键读取分类；无行返回 ErrCategoryNotFound。
	GetByID(ctx context.Context, id uint64) (*Category, error)
}

// ArticlePage 是文章列表的分页结果。
//
// 不复用其它域的 Page 类型：跨域 import 被域隔离规则禁止，且这里只带
// 「当前页 + 总数」，与 API-DESIGN §1.2 的 data/meta 形状对齐。
type ArticlePage struct {
	Items      []Article
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// ArticleService 是文章用例层。
type ArticleService struct {
	repo     ArticleRepository
	category CategoryReader
	// now 可在测试中替换；生产由构造函数设为 time.Now。
	//
	// 时间必须由服务端决定：客户端传入的「现在」可以让定时发布提前生效，
	// 也可以让已过期的强制复读时间永远不到点。
	now func() time.Time
}

// NewArticleService 构造服务。
//
// **fail-closed**：任一依赖为 nil 直接拒绝构造，而不是等第一次调用才 panic。
// 漏注入依赖属于装配错误，必须在 `cmd/` 启动阶段暴露。
func NewArticleService(repo ArticleRepository, category CategoryReader,
	now func() time.Time) (*ArticleService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: ArticleRepository 不能为 nil（服务装配缺失）")
	}
	if category == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: CategoryReader 不能为 nil（服务装配缺失）")
	}
	if now == nil {
		now = time.Now
	}
	return &ArticleService{repo: repo, category: category, now: now}, nil
}

// Create 新建文章（**一律为草稿**）。
//
// 创建不带状态参数：把「上线」混进创建会让两个动作共享同一套幂等语义，
// 而它们的风险完全不同（重复创建是冗余草稿，重复发布是线上内容变更）。
//
// 输入用指针：结构体 144 字节，按值传递会触发 gocritic 的 hugeParam；
// 且 Normalized 是原地归一，调用方的字面量会被改写（调用方应传副本）。
func (s *ArticleService) Create(ctx context.Context, in *ArticleInput) (*Article, error) {
	if s == nil || s.repo == nil || s.category == nil || s.now == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: ArticleService 未初始化（必须用 NewArticleService 构造）")
	}
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "创建文章的输入不能为 nil")
	}
	// Validate 内部会先做归一（原地生效），这里不再单独调用 Normalized，
	// 否则「归一 → 校验 → 再归一」会给人两处规则的错觉。
	if err := in.Validate(); err != nil {
		return nil, err
	}

	// 分类归属校验：分类必须存在且内容类型一致。
	//
	// 不校验的后果是「公告文章挂在帮助分类下」：公开站点的帮助分类页会
	// 列出公告，而公告列表页又看不到它——两处都「正常渲染」，没人会发现
	// 归属错了。跨内容类型引用一律拒绝，不做自动纠正。
	if in.CategoryID != nil {
		if err := s.validateCategory(ctx, *in.CategoryID, in.Type); err != nil {
			return nil, err
		}
	}

	// PublishAt 仅作为「定时发布」的预告存下来；真正生效仍要等状态
	// 变为 published。过去时间也存原值：创建时填过去时刻没有业务意义，
	// 但静默改成 now 会让审计看到的时间与用户填的不一致。
	// 操作人取本地副本再取址：in 是调用方持有的指针，直接 &in.ActorID
	// 会让文章的 CreatedBy 与调用方的结构体共享同一块内存，
	// 调用方之后改写 ActorID 就会改掉「谁创建的」这个审计事实。
	actorID := in.ActorID
	article := &Article{
		Type:            in.Type,
		CategoryID:      in.CategoryID,
		Title:           in.Title,
		Slug:            in.Slug,
		Summary:         in.Summary,
		Content:         in.Content,
		Keywords:        in.Keywords,
		CoverImage:      in.CoverImage,
		Status:          ArticleDraft,
		IsPinned:        in.IsPinned,
		IsRecommended:   in.IsRecommended,
		SortOrder:       in.SortOrder,
		RequireRereadAt: in.RequireRereadAt,
		PublishAt:       in.PublishAt,
		CreatedBy:       &actorID,
		UpdatedBy:       &actorID,
		Operator:        in.Operator,
		Remark:          in.Remark,
	}
	// 分类名快照：分类日后被删除或改名时，历史文章仍能展示它当时的归属。
	// 快照失败不能阻断创建——文章没有分类也是合法状态（category_id 可空）。
	if in.CategoryID != nil {
		if category, err := s.category.GetByID(ctx, *in.CategoryID); err == nil && category != nil {
			name := category.Name
			article.CategoryName = &name
		}
	}

	if err := s.repo.Insert(ctx, article); err != nil {
		if errors.Is(err, ErrArticleSlugTaken) {
			// slug 冲突是用户可纠正的输入问题（换一个 slug），报 422 而不是 500。
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"文章 slug 已被占用：%q（slug 必须全局唯一，且已删文章仍占用其 slug）", in.Slug)
		}
		return nil, fmt.Errorf("content: 创建文章失败: %w", err)
	}
	if article.ID == 0 {
		// 主键回填失败说明适配器没实现 Insert 的后置条件；
		// 继续返回会让调用方拿到一篇「ID 为 0」的文章并在下一步引用它。
		return nil, errs.New(errs.CodePLTInternal,
			"content: 文章创建后未回填 ID（仓储适配器实现缺陷）")
	}
	return article, nil
}

// validateCategory 校验分类存在且内容类型一致。
func (s *ArticleService) validateCategory(ctx context.Context, id uint64, want Type) error {
	category, err := s.category.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrCategoryNotFound) {
			// 引用一个不存在的分类属于入参错误（422），不是「文章不存在」（404）：
			// 客户端要改的是分类 ID，而不是去翻别的文章。
			return errs.Newf(errs.CodePLTValidationFailed,
				"分类 %d 不存在，不能作为文章归属", id)
		}
		return fmt.Errorf("content: 读取分类 %d 失败: %w", id, err)
	}
	if category == nil {
		return errs.Newf(errs.CodePLTValidationFailed,
			"分类 %d 不存在，不能作为文章归属", id)
	}
	if category.ID != id {
		// 适配器返回了别的行（参数串行或 JOIN 错位）：宁可报错也不能把
		// 文章挂到一个用户从未选择的分类上。
		return errs.Newf(errs.CodePLTInternal,
			"分类读取错位：请求 id=%d，返回 id=%d（仓储适配器实现缺陷）", id, category.ID)
	}
	if category.Type != want {
		return errs.Newf(errs.CodePLTValidationFailed,
			"分类 %d 属于 %s，不能挂载 %s 文章（跨内容类型归属会让两个列表页都错）",
			id, string(category.Type), string(want))
	}
	return nil
}

// GetForAdmin 读取文章详情，**允许已软删**。
//
// 管理端要能回看已删文章：公告删除后，notification 域的已读记录仍指向它，
// 客诉排查时需要一个能打开详情页的入口。只在下线/删除后不可编辑（见
// ChangeStatus），而不是不可见。
func (s *ArticleService) GetForAdmin(ctx context.Context, id uint64) (*Article, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: ArticleService 未初始化（必须用 NewArticleService 构造）")
	}
	if err := validateArticleID(id); err != nil {
		return nil, err
	}
	article, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrArticleNotFound) {
			return nil, articleNotFoundError(id)
		}
		return nil, fmt.Errorf("content: 读取文章 %d 失败: %w", id, err)
	}
	if article == nil {
		return nil, articleNotFoundError(id)
	}
	if article.ID != id {
		return nil, errs.Newf(errs.CodePLTInternal,
			"文章读取错位：请求 id=%d，返回 id=%d（仓储适配器实现缺陷）", id, article.ID)
	}
	return article, nil
}

// GetPublic 读取公众端可见的文章。
//
// 已删、草稿、下线、定时未到点一律返回同一个 404（反枚举，见文件头注释）。
func (s *ArticleService) GetPublic(ctx context.Context, id uint64) (*Article, error) {
	if s == nil || s.repo == nil || s.now == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: ArticleService 未初始化（必须用 NewArticleService 构造）")
	}
	if err := validateArticleID(id); err != nil {
		return nil, err
	}
	article, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrArticleNotFound) {
			return nil, articleNotFoundError(id)
		}
		return nil, fmt.Errorf("content: 读取文章 %d 失败: %w", id, err)
	}
	if article == nil || !article.PubliclyVisible(s.now()) {
		return nil, articleNotFoundError(id)
	}
	if article.ID != id {
		// 适配器返回了别的行：返回它会把另一篇（可能是草稿）的内容
		// 当成请求的文章发布出去，必须报实现缺陷。
		return nil, errs.Newf(errs.CodePLTInternal,
			"文章读取错位：请求 id=%d，返回 id=%d（仓储适配器实现缺陷）", id, article.ID)
	}
	return article, nil
}

// ListPublic 分页列出公众端可见文章。
//
// 分页参数非法时归一化而不是报 422：翻到越界页的用户应看到空列表，
// 而不是一个参数错误页。
//
// categoryID 为 nil 表示不按分类过滤；非 nil 时先确认分类存在，
// 否则「分类 999 下 0 篇文章」会让运营以为分类被清空了。
func (s *ArticleService) ListPublic(ctx context.Context, contentType Type,
	categoryID *uint64, page, pageSize int32) (*ArticlePage, error) {
	if s == nil || s.repo == nil || s.category == nil || s.now == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: ArticleService 未初始化（必须用 NewArticleService 构造）")
	}
	if !contentType.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"内容类型非法：%q（只允许 notice/help）", string(contentType))
	}
	if categoryID != nil {
		if *categoryID == 0 {
			return nil, errs.New(errs.CodePLTValidationFailed, "分类 ID 为 0（应为 nil 或非零 ID）")
		}
		category, err := s.category.GetByID(ctx, *categoryID)
		if err != nil {
			if errors.Is(err, ErrCategoryNotFound) {
				return nil, categoryNotFoundError(*categoryID)
			}
			return nil, fmt.Errorf("content: 读取分类 %d 失败: %w", *categoryID, err)
		}
		if category == nil {
			return nil, categoryNotFoundError(*categoryID)
		}
		if category.Type != contentType {
			// 分类存在但类型不符：返回空列表会让人以为「这个分类下没有公告」，
			// 实际上是调用方用错了分类 ID。明确报错，前端可据错误码提示。
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"分类 %d 属于 %s，不能用于 %s 列表",
				*categoryID, string(category.Type), string(contentType))
		}
	}

	page, pageSize = normalizePaging(page, pageSize)
	now := s.now()

	total, err := s.repo.CountPublic(ctx, contentType, categoryID, now)
	if err != nil {
		return nil, fmt.Errorf("content: 统计公开文章失败: %w", err)
	}
	if total < 0 {
		// COUNT 不可能为负：负数说明适配器或数据异常。
		return nil, errs.Newf(errs.CodePLTInternal, "公开文章计数为负：%d，数据或仓储适配器异常", total)
	}
	if total == 0 {
		return emptyArticlePage(page, pageSize, 0), nil
	}
	offset, ok := pagingOffset(page, pageSize)
	if !ok || int64(offset) >= total {
		return emptyArticlePage(page, pageSize, total), nil
	}

	items, err := s.repo.ListPublic(ctx, contentType, categoryID, now, pageSize, offset)
	if err != nil {
		return nil, fmt.Errorf("content: 查询公开文章失败: %w", err)
	}
	out := make([]Article, 0, len(items))
	for i := range items {
		// 二次过滤：适配器漏写过滤条件时也不能把不可见内容送出去。
		// 这会让本页条数偶尔少于 pageSize，但与「泄漏」相比是可接受的偏差。
		if !items[i].PubliclyVisible(now) {
			continue
		}
		out = append(out, items[i])
	}
	return &ArticlePage{
		Items:      out,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: totalPages(total, pageSize),
	}, nil
}

// ChangeStatus 执行一次发布状态转换。
//
// 流程：读取 → 校验状态机 → 内存里应用转换（算好 publish_at）→ CAS 写回。
// CAS 的 `from` 用读取到的当前状态：若两次读取之间有别人改过状态，
// 写回会失败并返回冲突，调用方重试即可看到最新状态。
//
// 不做「发布即刷新 PublishAt」以外的副作用：通知推送、sitemap 刷新都是
// 订阅方的事（领域事件在后续批次），本服务不直接调用其它域。
//
// actorID 是执行本次变更的管理员 ID：审计必须知道「是谁发布的」，
// 不能沿用文章上一次的 UpdatedBy（那是上一位编辑者，可能早已离线）。
func (s *ArticleService) ChangeStatus(ctx context.Context, id uint64,
	next ArticleStatus, actorID uint64) (*Article, error) {
	if s == nil || s.repo == nil || s.now == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: ArticleService 未初始化（必须用 NewArticleService 构造）")
	}
	if err := validateArticleID(id); err != nil {
		return nil, err
	}
	if actorID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"操作人 actorID 不能为 0（审计必须能定位到具体管理员）")
	}
	now := s.now()
	article, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrArticleNotFound) {
			return nil, articleNotFoundError(id)
		}
		return nil, fmt.Errorf("content: 读取文章 %d 失败: %w", id, err)
	}
	if article == nil {
		return nil, articleNotFoundError(id)
	}
	if article.ID != id {
		// 适配器返回了别的行：继续走会把另一篇文章的状态改掉。
		// 这类错位一旦发生，CAS 的 from 也是错的，写库等于任意改写。
		return nil, errs.Newf(errs.CodePLTInternal,
			"文章读取错位：请求 id=%d，返回 id=%d（仓储适配器实现缺陷）", id, article.ID)
	}
	if article.Deleted() {
		// 已删文章不提供恢复入口（LEGACY-TABLES §4.2-4）：允许发布等于复活。
		return nil, articleNotFoundError(id)
	}
	from := article.Status
	if err := article.TransitionTo(next, now); err != nil {
		return nil, err
	}
	// 返回的视图也要反映本次操作人：调用方可能直接回显它，
	// 不一致会让人以为「刚发布完，操作人还是上一任」。
	article.UpdatedBy = &actorID
	if err := s.repo.UpdateStatus(ctx, id, from, next,
		article.PublishAt, article.LastPublishedAt, actorID); err != nil {
		if errors.Is(err, ErrArticleStatusConflict) {
			// 本域尚未登记 CNT_ARTICLE_STATUS_CONFLICT（409），暂用 422：
			// 它至少是「客户端可纠正/可重试」的语义，不会像 500 那样
			// 让客户端误以为服务故障而做指数退避。专用码登记后替换。
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"文章 %d 的发布状态已被并发修改，请刷新后重试", id)
		}
		return nil, fmt.Errorf("content: 更新文章 %d 发布状态失败: %w", id, err)
	}
	return article, nil
}

// validateArticleID 校验文章 ID（0 会被越权利用成「未指定」）。
func validateArticleID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "文章 ID 不能为 0")
	}
	return nil
}

// emptyArticlePage 构造空页。
//
// Items 一律非 nil 空切片：JSON 的 `[]` 与 `null` 对前端是两种形状，
// `null` 会让 `.map/.length` 直接崩掉，而空列表不是异常状态。
func emptyArticlePage(page, pageSize int32, total int64) *ArticlePage {
	return &ArticlePage{
		Items:      []Article{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: totalPages(total, pageSize),
	}
}
