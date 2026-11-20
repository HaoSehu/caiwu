package content

// 文章服务单测：创建 / 分类归属 / 公开与管理端读取 / 发布状态机。
//
// 拒绝路径是本文件的重点：
//   - 公开读取必须把「已删 / 草稿 / 下线 / 定时未到点」统一报成 404（反枚举）；
//   - 分类归属的跨类型引用必须拒绝（否则两套站点导航互相串页）；
//   - 状态 CAS 冲突必须向上暴露为可重试的错误，不能静默覆盖。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memArticles 是 ArticleRepository 的内存替身。
type memArticles struct {
	rows map[uint64]*Article
	// nextID 模拟 AUTO_INCREMENT 回填。
	nextID uint64
	// insertErr / getErr / listErr / countErr / updateErr 用于注入故障。
	insertErr error
	getErr    error
	listErr   error
	countErr  error
	updateErr error
	// updateCalls 记录 CAS 写回次数，供断言「校验失败时不得写库」。
	updateCalls int
	// conflictNext 为 true 时下一次 UpdateStatus 返回冲突。
	conflictNext bool
}

func newMemArticles(rows ...Article) *memArticles {
	m := &memArticles{rows: make(map[uint64]*Article), nextID: 100}
	for i := range rows {
		row := rows[i]
		m.rows[row.ID] = &row
		if row.ID >= m.nextID {
			m.nextID = row.ID + 1
		}
	}
	return m
}

func (m *memArticles) Insert(_ context.Context, article *Article) error {
	if m.insertErr != nil {
		return m.insertErr
	}
	for _, existing := range m.rows {
		if existing.Slug == article.Slug {
			return ErrArticleSlugTaken
		}
	}
	article.ID = m.nextID
	m.nextID++
	article.CreatedAt = time.Now()
	article.UpdatedAt = article.CreatedAt
	cp := *article
	m.rows[article.ID] = &cp
	return nil
}

func (m *memArticles) GetByID(_ context.Context, id uint64) (*Article, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	row, ok := m.rows[id]
	if !ok {
		return nil, ErrArticleNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memArticles) ListPublic(_ context.Context, typ Type, categoryID *uint64,
	now time.Time, limit, offset int32) ([]Article, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	all := make([]Article, 0, len(m.rows))
	for _, row := range m.rows {
		if row.Type != typ {
			continue
		}
		if categoryID != nil && (row.CategoryID == nil || *row.CategoryID != *categoryID) {
			continue
		}
		if !row.PubliclyVisible(now) {
			continue
		}
		all = append(all, *row)
	}
	// 简化排序：置顶优先，再按 ID 升序（足够驱动分页断言）。
	sortArticles(all)
	if int(offset) >= len(all) {
		return []Article{}, nil
	}
	end := int(offset) + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return append([]Article(nil), all[offset:end]...), nil
}

func sortArticles(items []Article) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0; j-- {
			if items[j].IsPinned && !items[j-1].IsPinned {
				items[j], items[j-1] = items[j-1], items[j]
				continue
			}
			if items[j].IsPinned == items[j-1].IsPinned && items[j].ID < items[j-1].ID {
				items[j], items[j-1] = items[j-1], items[j]
				continue
			}
			break
		}
	}
}

func (m *memArticles) CountPublic(_ context.Context, typ Type, categoryID *uint64,
	now time.Time) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	var n int64
	for _, row := range m.rows {
		if row.Type != typ {
			continue
		}
		if categoryID != nil && (row.CategoryID == nil || *row.CategoryID != *categoryID) {
			continue
		}
		if row.PubliclyVisible(now) {
			n++
		}
	}
	return n, nil
}

func (m *memArticles) UpdateStatus(_ context.Context, id uint64, from, to ArticleStatus,
	publishAt, lastPublishedAt *time.Time, _ uint64) error {
	m.updateCalls++
	if m.updateErr != nil {
		return m.updateErr
	}
	if m.conflictNext {
		return ErrArticleStatusConflict
	}
	row, ok := m.rows[id]
	if !ok {
		return ErrArticleNotFound
	}
	if row.Status != from {
		return ErrArticleStatusConflict
	}
	row.Status = to
	row.PublishAt = publishAt
	row.LastPublishedAt = lastPublishedAt
	return nil
}

// fixedNow 返回固定时钟，避免用例依赖真实时间。
func fixedNow() time.Time { return time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC) }

func mustArticleService(t *testing.T, repo ArticleRepository, category CategoryReader) *ArticleService {
	t.Helper()
	svc, err := NewArticleService(repo, category, fixedNow)
	if err != nil {
		t.Fatalf("构造 ArticleService 失败: %v", err)
	}
	return svc
}

// categoryFixture 提供文章服务所需的分类读取替身。
func categoryFixture(rows ...Category) *memCategories { return &memCategories{rows: rows} }

// articleRow 构造一篇文章。
func articleRow(id uint64, typ Type, status ArticleStatus) Article {
	return Article{
		ID:        id,
		Type:      typ,
		Title:     "标题-" + itoaU64(id),
		Slug:      "slug-" + itoaU64(id),
		Content:   "正文",
		Status:    status,
		CreatedAt: fixedNow().Add(-24 * time.Hour),
		UpdatedAt: fixedNow().Add(-24 * time.Hour),
	}
}

// ── 构造器 ──

func TestNewArticleServiceFailClosed(t *testing.T) {
	repo := newMemArticles()
	cats := categoryFixture()
	if _, err := NewArticleService(nil, cats, nil); err == nil {
		t.Fatal("nil 仓储应拒绝构造")
	}
	if _, err := NewArticleService(repo, nil, nil); err == nil {
		t.Fatal("nil 分类读取应拒绝构造")
	}
	// nil 时钟应回落到 time.Now 而不是拒绝（时钟不是业务依赖）
	svc, err := NewArticleService(repo, cats, nil)
	if err != nil {
		t.Fatalf("nil 时钟不应拒绝构造: %v", err)
	}
	if svc.now == nil {
		t.Fatal("nil 时钟应回落到 time.Now")
	}
}

func TestArticleServiceZeroValueRejected(t *testing.T) {
	var svc ArticleService
	if _, err := svc.Create(context.Background(), validArticleInput()); err == nil {
		t.Fatal("零值服务 Create 应报错")
	}
	if _, err := svc.GetPublic(context.Background(), 1); err == nil {
		t.Fatal("零值服务 GetPublic 应报错")
	}
	if _, err := svc.GetForAdmin(context.Background(), 1); err == nil {
		t.Fatal("零值服务 GetForAdmin 应报错")
	}
	if _, err := svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42); err == nil {
		t.Fatal("零值服务 ChangeStatus 应报错")
	}
	if _, err := svc.ListPublic(context.Background(), TypeNotice, nil, 1, 20); err == nil {
		t.Fatal("零值服务 ListPublic 应报错")
	}
}

// ── 创建 ──

func TestCreateHappyDraft(t *testing.T) {
	repo := newMemArticles()
	cats := categoryFixture(categoryRow(5, TypeNotice, nil, "平台公告", 1))
	svc := mustArticleService(t, repo, cats)

	in := validArticleInput()
	in.CategoryID = ptrU64(5)
	in.Summary = ptrStr("  摘要  ")
	got, err := svc.Create(context.Background(), in)
	if err != nil {
		t.Fatalf("合法创建不应报错: %v", err)
	}
	if got.Status != ArticleDraft {
		t.Fatalf("新建文章必须是草稿，实际 %q", got.Status)
	}
	if got.ID == 0 {
		t.Fatal("应回填 ID")
	}
	if got.CategoryName == nil || *got.CategoryName != "平台公告" {
		t.Fatalf("应写入分类名快照，实际 %v", got.CategoryName)
	}
	if got.Summary == nil || *got.Summary != "摘要" {
		t.Fatalf("摘要应去首尾空白，实际 %v", got.Summary)
	}
	if got.CreatedBy == nil || *got.CreatedBy != in.ActorID {
		t.Fatalf("创建人应为 ActorID，实际 %v", got.CreatedBy)
	}
}

func TestCreateRejectsInvalidInput(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), categoryFixture())
	in := validArticleInput()
	in.ActorID = 0
	requireValidationError(t, mustErr(svc.Create(context.Background(), in)), "非法输入")
}

func TestCreateRejectsMissingCategory(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), categoryFixture())
	in := validArticleInput()
	in.CategoryID = ptrU64(999)
	requireValidationError(t, mustErr(svc.Create(context.Background(), in)), "分类不存在")
}

func TestCreateRejectsCrossTypeCategory(t *testing.T) {
	// 帮助分类不能挂公告文章：两套站点导航会互相串页。
	cats := categoryFixture(categoryRow(3, TypeHelp, nil, "账号问题", 1))
	svc := mustArticleService(t, newMemArticles(), cats)
	in := validArticleInput() // notice
	in.CategoryID = ptrU64(3)
	requireValidationError(t, mustErr(svc.Create(context.Background(), in)), "跨类型归属")
}

func TestCreateCategoryReadErrorPropagates(t *testing.T) {
	boom := errors.New("db down")
	cats := &memCategories{getErr: boom}
	svc := mustArticleService(t, newMemArticles(), cats)
	in := validArticleInput()
	in.CategoryID = ptrU64(3)
	err := mustErr(svc.Create(context.Background(), in))
	if !errors.Is(err, boom) {
		t.Fatalf("分类读取错误应保留原始原因，实际 %v", err)
	}
}

func TestCreateRejectsCategoryIDMismatch(t *testing.T) {
	// 适配器返回了别的行：必须报内部错误，不能把文章挂到未选择的分类上。
	cats := &misroutedCategory{returned: categoryRow(8, TypeNotice, nil, "别的分类", 1)}
	svc, err := NewArticleService(newMemArticles(), cats, fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	in := validArticleInput()
	in.CategoryID = ptrU64(7)
	e := errs.As(mustErr(svc.Create(context.Background(), in)))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("分类读取错位应报 PLT_INTERNAL，实际 %v", err)
	}
}

// misroutedCategory 返回一行 ID 与请求不一致的分类。
type misroutedCategory struct{ returned Category }

func (m *misroutedCategory) GetByID(context.Context, uint64) (*Category, error) {
	row := m.returned
	return &row, nil
}
func (m *misroutedCategory) ListAll(context.Context) ([]Category, error) { return nil, nil }

func TestCreateSlugTaken(t *testing.T) {
	repo := newMemArticles(articleRow(1, TypeNotice, ArticleDraft))
	svc := mustArticleService(t, repo, categoryFixture())
	in := validArticleInput()
	in.Slug = "slug-1" // 与既有行冲突
	requireValidationError(t, mustErr(svc.Create(context.Background(), in)), "slug 冲突")

	// 泛化错误必须向上传播
	repo2 := newMemArticles()
	repo2.insertErr = errors.New("db down")
	svc2 := mustArticleService(t, repo2, categoryFixture())
	err := mustErr(svc2.Create(context.Background(), validArticleInput()))
	if !errors.Is(err, repo2.insertErr) {
		t.Fatalf("插入错误应保留原始原因，实际 %v", err)
	}
}

// ── 读取：管理端 vs 公众端 ──

func TestGetForAdminAllowsDeleted(t *testing.T) {
	deletedAt := fixedNow().Add(-time.Hour)
	row := articleRow(1, TypeNotice, ArticleOffline)
	row.DeletedAt = &deletedAt
	svc := mustArticleService(t, newMemArticles(row), categoryFixture())

	got, err := svc.GetForAdmin(context.Background(), 1)
	if err != nil {
		t.Fatalf("管理端应能读到已删文章（审计/已读记录需要）: %v", err)
	}
	if got.ID != 1 {
		t.Fatalf("应返回文章 1，实际 %d", got.ID)
	}
}

func TestGetForAdminNotFound(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), categoryFixture())
	requireNotFoundError(t, mustErr(svc.GetForAdmin(context.Background(), 42)), "文章不存在")
	if e := errs.As(mustErr(svc.GetForAdmin(context.Background(), 42))); e.Code != errs.CodeCNTArticleNotFound {
		t.Fatalf("应使用 CNT_ARTICLE_NOT_FOUND，实际 %s", e.Code)
	}
}

func TestGetForAdminRejectsZeroID(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), categoryFixture())
	requireValidationError(t, mustErr(svc.GetForAdmin(context.Background(), 0)), "ID 为 0")
}

func TestGetPublicVisibilityRejections(t *testing.T) {
	now := fixedNow()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	deletedAt := now.Add(-time.Hour)

	cases := []struct {
		name string
		row  Article
	}{
		{"草稿", articleRow(1, TypeNotice, ArticleDraft)},
		{"已下线", articleRow(2, TypeNotice, ArticleOffline)},
		{"已软删", func() Article {
			row := articleRow(3, TypeNotice, ArticlePublished)
			row.DeletedAt = &deletedAt
			return row
		}()},
		{"定时未到点", func() Article {
			row := articleRow(4, TypeNotice, ArticlePublished)
			row.PublishAt = &future
			return row
		}()},
	}
	svc := mustArticleService(t, newMemArticles(cases[0].row, cases[1].row, cases[2].row, cases[3].row),
		categoryFixture())
	for _, tc := range cases {
		err := mustErr(svc.GetPublic(context.Background(), tc.row.ID))
		requireNotFoundError(t, err, tc.name)
		// 未发布与不存在必须同形（同一个错误码），否则可被枚举
		if e := errs.As(err); e.Code != errs.CodeCNTArticleNotFound {
			t.Fatalf("%s：应使用 CNT_ARTICLE_NOT_FOUND，实际 %s", tc.name, e.Code)
		}
	}

	// 到点后可见
	visible := articleRow(5, TypeNotice, ArticlePublished)
	visible.PublishAt = &past
	svc2 := mustArticleService(t, newMemArticles(visible), categoryFixture())
	if _, err := svc2.GetPublic(context.Background(), 5); err != nil {
		t.Fatalf("发布到点的文章应可见: %v", err)
	}
}

func TestGetPublicRepoErrorPropagates(t *testing.T) {
	boom := errors.New("db down")
	repo := newMemArticles()
	repo.getErr = boom
	svc := mustArticleService(t, repo, categoryFixture())
	err := mustErr(svc.GetPublic(context.Background(), 1))
	if !errors.Is(err, boom) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

func TestGetPublicRejectsMismatchedRow(t *testing.T) {
	repo := &misroutedArticles{returned: articleRow(9, TypeNotice, ArticlePublished)}
	svc, err := NewArticleService(repo, categoryFixture(), fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc.GetForAdmin(context.Background(), 8)))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("读取错位应报 PLT_INTERNAL，实际 %v", err)
	}
}

// misroutedArticles 返回一行 ID 与请求不一致的文章。
type misroutedArticles struct{ returned Article }

func (m *misroutedArticles) Insert(context.Context, *Article) error { return nil }
func (m *misroutedArticles) GetByID(context.Context, uint64) (*Article, error) {
	row := m.returned
	return &row, nil
}
func (m *misroutedArticles) ListPublic(context.Context, Type, *uint64,
	time.Time, int32, int32) ([]Article, error) {
	return nil, nil
}
func (m *misroutedArticles) CountPublic(context.Context, Type, *uint64,
	time.Time) (int64, error) {
	return 0, nil
}
func (m *misroutedArticles) UpdateStatus(context.Context, uint64, ArticleStatus, ArticleStatus,
	*time.Time, *time.Time, uint64) error {
	return nil
}

// ── 列表 ──

func TestListPublicHappy(t *testing.T) {
	repo := newMemArticles(
		articleRow(1, TypeNotice, ArticlePublished),
		articleRow(2, TypeNotice, ArticlePublished),
		articleRow(3, TypeNotice, ArticleDraft),   // 不可见
		articleRow(4, TypeHelp, ArticlePublished), // 类型不同
	)
	svc := mustArticleService(t, repo, categoryFixture())
	page, err := svc.ListPublic(context.Background(), TypeNotice, nil, 1, 20)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("应只返回 2 篇可见公告，实际 total=%d items=%d", page.Total, len(page.Items))
	}
	if page.Page != 1 || page.PageSize != 20 || page.TotalPages != 1 {
		t.Fatalf("分页元数据错误：%+v", page)
	}
	// 置顶优先
	pinned := articleRow(5, TypeNotice, ArticlePublished)
	pinned.IsPinned = true
	repo2 := newMemArticles(articleRow(1, TypeNotice, ArticlePublished), pinned)
	svc2 := mustArticleService(t, repo2, categoryFixture())
	page2, err := svc2.ListPublic(context.Background(), TypeNotice, nil, 1, 20)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if page2.Items[0].ID != 5 {
		t.Fatalf("置顶文章应排第一，实际 %d", page2.Items[0].ID)
	}
}

func TestListPublicRejectsBadType(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), categoryFixture())
	requireValidationError(t,
		mustErr(svc.ListPublic(context.Background(), "blog", nil, 1, 20)), "非法内容类型")
}

func TestListPublicCategoryChecks(t *testing.T) {
	cats := categoryFixture(
		categoryRow(5, TypeNotice, nil, "公告分类", 1),
		categoryRow(6, TypeHelp, nil, "帮助分类", 1),
	)
	svc := mustArticleService(t, newMemArticles(), cats)

	// 分类 ID 为 0
	requireValidationError(t,
		mustErr(svc.ListPublic(context.Background(), TypeNotice, ptrU64(0), 1, 20)),
		"分类 ID 为 0")

	// 分类不存在
	requireNotFoundError(t,
		mustErr(svc.ListPublic(context.Background(), TypeNotice, ptrU64(99), 1, 20)),
		"分类不存在")

	// 分类存在但类型不符
	requireValidationError(t,
		mustErr(svc.ListPublic(context.Background(), TypeNotice, ptrU64(6), 1, 20)),
		"分类类型不符")
}

func TestListPublicEmptyAndOvershoot(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), categoryFixture())
	page, err := svc.ListPublic(context.Background(), TypeNotice, nil, 1, 20)
	if err != nil {
		t.Fatalf("空库不应报错: %v", err)
	}
	if page.Items == nil {
		t.Fatal("空列表必须是 [] 而不是 nil")
	}

	// 越界页返回空页但保留 total
	repo := newMemArticles(articleRow(1, TypeNotice, ArticlePublished))
	svc2 := mustArticleService(t, repo, categoryFixture())
	page2, err := svc2.ListPublic(context.Background(), TypeNotice, nil, 5, 20)
	if err != nil {
		t.Fatalf("越界页不应报错: %v", err)
	}
	if page2.Total != 1 || len(page2.Items) != 0 {
		t.Fatalf("越界页应返回空列表与 total=1，实际 %+v", page2)
	}
}

func TestListPublicNegativeCountIsInternal(t *testing.T) {
	repo := &negativeCountArticles{}
	svc, err := NewArticleService(repo, categoryFixture(), fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc.ListPublic(context.Background(), TypeNotice, nil, 1, 20)))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("负计数应报 PLT_INTERNAL，实际 %v", err)
	}
}

// negativeCountArticles 模拟适配器返回负计数。
type negativeCountArticles struct{}

func (n *negativeCountArticles) Insert(context.Context, *Article) error { return nil }
func (n *negativeCountArticles) GetByID(context.Context, uint64) (*Article, error) {
	return nil, ErrArticleNotFound
}
func (n *negativeCountArticles) ListPublic(context.Context, Type, *uint64,
	time.Time, int32, int32) ([]Article, error) {
	return nil, nil
}
func (n *negativeCountArticles) CountPublic(context.Context, Type, *uint64,
	time.Time) (int64, error) {
	return -3, nil
}
func (n *negativeCountArticles) UpdateStatus(context.Context, uint64, ArticleStatus, ArticleStatus,
	*time.Time, *time.Time, uint64) error {
	return nil
}

func TestListPublicListErrorPropagates(t *testing.T) {
	repo := newMemArticles(articleRow(1, TypeNotice, ArticlePublished))
	repo.listErr = errors.New("db down")
	svc := mustArticleService(t, repo, categoryFixture())
	err := mustErr(svc.ListPublic(context.Background(), TypeNotice, nil, 1, 20))
	if !errors.Is(err, repo.listErr) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

// TestListPublicSecondFilterDropsLeakedRows 适配器漏过滤时，二次过滤必须兜住。
func TestListPublicSecondFilterDropsLeakedRows(t *testing.T) {
	repo := &leakyArticles{}
	svc, err := NewArticleService(repo, categoryFixture(), fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	page, err := svc.ListPublic(context.Background(), TypeNotice, nil, 1, 20)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("草稿与已删文章不得出现在公开列表，实际 %d 条", len(page.Items))
	}
}

// leakyArticles 模拟「CountPublic 返回 2、ListPublic 把不可见行也返回」的适配器。
type leakyArticles struct{}

func (l *leakyArticles) Insert(context.Context, *Article) error { return nil }
func (l *leakyArticles) GetByID(context.Context, uint64) (*Article, error) {
	return nil, ErrArticleNotFound
}
func (l *leakyArticles) ListPublic(context.Context, Type, *uint64,
	time.Time, int32, int32) ([]Article, error) {
	deletedAt := fixedNow().Add(-time.Hour)
	draft := articleRow(1, TypeNotice, ArticleDraft)
	removed := articleRow(2, TypeNotice, ArticlePublished)
	removed.DeletedAt = &deletedAt
	return []Article{draft, removed}, nil
}
func (l *leakyArticles) CountPublic(context.Context, Type, *uint64,
	time.Time) (int64, error) {
	return 2, nil
}
func (l *leakyArticles) UpdateStatus(context.Context, uint64, ArticleStatus, ArticleStatus,
	*time.Time, *time.Time, uint64) error {
	return nil
}

// ── 发布状态机 ──

func TestChangeStatusPublish(t *testing.T) {
	draft := articleRow(1, TypeNotice, ArticleDraft)
	repo := newMemArticles(draft)
	svc := mustArticleService(t, repo, categoryFixture())

	got, err := svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42)
	if err != nil {
		t.Fatalf("发布应成功: %v", err)
	}
	if got.Status != ArticlePublished {
		t.Fatalf("状态应为 published，实际 %q", got.Status)
	}
	if got.PublishAt == nil || !got.PublishAt.Equal(fixedNow()) {
		t.Fatalf("PublishAt 应补为服务端 now，实际 %v", got.PublishAt)
	}
	if repo.updateCalls != 1 {
		t.Fatalf("应只写库一次，实际 %d", repo.updateCalls)
	}
}

func TestChangeStatusRejections(t *testing.T) {
	repo := newMemArticles(
		articleRow(1, TypeNotice, ArticleDraft),
		articleRow(2, TypeNotice, ArticlePublished),
	)
	svc := mustArticleService(t, repo, categoryFixture())

	// 草稿 → 下线：非法转换
	requireValidationError(t,
		mustErr(svc.ChangeStatus(context.Background(), 1, ArticleOffline, 42)), "draft→offline")
	// 已发布 → 已发布：重复发布
	requireValidationError(t,
		mustErr(svc.ChangeStatus(context.Background(), 2, ArticlePublished, 42)), "重复发布")
	// 非法目标状态
	requireValidationError(t,
		mustErr(svc.ChangeStatus(context.Background(), 1, ArticleStatus("archived"), 42)), "非法目标状态")
	// ID 为 0
	requireValidationError(t,
		mustErr(svc.ChangeStatus(context.Background(), 0, ArticlePublished, 42)), "ID 为 0")
	// 不存在
	requireNotFoundError(t,
		mustErr(svc.ChangeStatus(context.Background(), 99, ArticlePublished, 42)), "不存在")

	if repo.updateCalls != 0 {
		t.Fatalf("校验失败时不得写库，实际写库 %d 次", repo.updateCalls)
	}
}

func TestChangeStatusRejectsDeleted(t *testing.T) {
	deletedAt := fixedNow().Add(-time.Hour)
	row := articleRow(1, TypeNotice, ArticleDraft)
	row.DeletedAt = &deletedAt
	repo := newMemArticles(row)
	svc := mustArticleService(t, repo, categoryFixture())

	requireNotFoundError(t,
		mustErr(svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42)), "已删文章不可发布")
	if repo.updateCalls != 0 {
		t.Fatalf("已删文章的发布不得写库，实际 %d 次", repo.updateCalls)
	}
}

func TestChangeStatusConflictIsRetryable(t *testing.T) {
	repo := newMemArticles(articleRow(1, TypeNotice, ArticleDraft))
	repo.conflictNext = true
	svc := mustArticleService(t, repo, categoryFixture())

	err := mustErr(svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42))
	e := errs.As(err)
	if e == nil {
		t.Fatalf("应返回业务错误，实际 %T", err)
	}
	if errs.Status(e.Code) != 422 {
		t.Fatalf("CAS 冲突应映射 4xx（可重试），实际 %d", errs.Status(e.Code))
	}
	if !strings.Contains(e.Detail, "并发修改") {
		t.Fatalf("文案应说明并发冲突，实际 %q", e.Detail)
	}
}

func TestChangeStatusRepoErrorPropagates(t *testing.T) {
	repo := newMemArticles(articleRow(1, TypeNotice, ArticleDraft))
	repo.updateErr = errors.New("db down")
	svc := mustArticleService(t, repo, categoryFixture())
	err := mustErr(svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42))
	if !errors.Is(err, repo.updateErr) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

func TestChangeStatusPublishEmptyContent(t *testing.T) {
	row := articleRow(1, TypeNotice, ArticleDraft)
	row.Content = "   "
	repo := newMemArticles(row)
	svc := mustArticleService(t, repo, categoryFixture())
	requireValidationError(t,
		mustErr(svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42)), "空正文发布")
}

// TestChangeStatusRejectsZeroActor 操作人为 0 的发布必须拒绝：
// 「谁发布的」是审计链的关键一环，0 会被当成一个不存在的管理员。
func TestChangeStatusRejectsZeroActor(t *testing.T) {
	repo := newMemArticles(articleRow(1, TypeNotice, ArticleDraft))
	svc := mustArticleService(t, repo, categoryFixture())
	requireValidationError(t,
		mustErr(svc.ChangeStatus(context.Background(), 1, ArticlePublished, 0)), "actorID 为 0")
	if repo.updateCalls != 0 {
		t.Fatalf("校验失败时不得写库，实际 %d 次", repo.updateCalls)
	}
}

// TestChangeStatusRecordsActor 发布后返回视图的 UpdatedBy 必须是本次操作人。
func TestChangeStatusRecordsActor(t *testing.T) {
	old := uint64(1)
	row := articleRow(1, TypeNotice, ArticleDraft)
	row.UpdatedBy = &old
	repo := newMemArticles(row)
	svc := mustArticleService(t, repo, categoryFixture())

	got, err := svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42)
	if err != nil {
		t.Fatalf("发布应成功: %v", err)
	}
	if got.UpdatedBy == nil || *got.UpdatedBy != 42 {
		t.Fatalf("UpdatedBy 应为本次操作人 42，实际 %v", got.UpdatedBy)
	}
	if got.CreatedBy != nil {
		t.Fatalf("不得改写 CreatedBy（创建事实），实际 %v", got.CreatedBy)
	}
}

// TestChangeStatusMismatchedRow CAS 写回前必须确认读到的是请求的那一行。
func TestChangeStatusMismatchedRow(t *testing.T) {
	repo := &misroutedArticles{returned: articleRow(9, TypeNotice, ArticleDraft)}
	svc, err := NewArticleService(repo, categoryFixture(), fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc.ChangeStatus(context.Background(), 8, ArticlePublished, 42)))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("读取错位应报 PLT_INTERNAL，实际 %v", err)
	}
}

// TestCreateMissingIDIsInternal 适配器未回填 ID 时必须报内部错误。
//
// 返回一篇 ID=0 的文章会让调用方在下一步引用一个不存在的主键，
// 错误被推迟到更难定位的地方。
func TestCreateMissingIDIsInternal(t *testing.T) {
	svc, err := NewArticleService(&noIDArticles{}, categoryFixture(), fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc.Create(context.Background(), validArticleInput())))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("未回填 ID 应报 PLT_INTERNAL，实际 %v", err)
	}
}

// noIDArticles 模拟未实现 Insert 后置条件的适配器。
type noIDArticles struct{}

func (n *noIDArticles) Insert(context.Context, *Article) error { return nil }
func (n *noIDArticles) GetByID(context.Context, uint64) (*Article, error) {
	return nil, ErrArticleNotFound
}
func (n *noIDArticles) ListPublic(context.Context, Type, *uint64,
	time.Time, int32, int32) ([]Article, error) {
	return nil, nil
}
func (n *noIDArticles) CountPublic(context.Context, Type, *uint64,
	time.Time) (int64, error) {
	return 0, nil
}
func (n *noIDArticles) UpdateStatus(context.Context, uint64, ArticleStatus, ArticleStatus,
	*time.Time, *time.Time, uint64) error {
	return nil
}

// nilRowArticles 模拟返回 (nil, nil) 的适配器（违反契约）。
type nilRowArticles struct{}

func (n *nilRowArticles) Insert(context.Context, *Article) error { return nil }
func (n *nilRowArticles) GetByID(context.Context, uint64) (*Article, error) {
	return nil, nil
}
func (n *nilRowArticles) ListPublic(context.Context, Type, *uint64,
	time.Time, int32, int32) ([]Article, error) {
	return nil, nil
}
func (n *nilRowArticles) CountPublic(context.Context, Type, *uint64,
	time.Time) (int64, error) {
	return 0, nil
}
func (n *nilRowArticles) UpdateStatus(context.Context, uint64, ArticleStatus, ArticleStatus,
	*time.Time, *time.Time, uint64) error {
	return nil
}

// TestNilRowIsNotFound 适配器返回 (nil, nil) 必须被翻译成 404 而不是 nil 解引用。
func TestNilRowIsNotFound(t *testing.T) {
	svc, err := NewArticleService(&nilRowArticles{}, categoryFixture(), fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	requireNotFoundError(t, mustErr(svc.GetForAdmin(context.Background(), 1)), "nil 行")
	requireNotFoundError(t, mustErr(svc.GetPublic(context.Background(), 1)), "nil 行")
	requireNotFoundError(t,
		mustErr(svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42)), "nil 行")
}

// TestGetPublicMismatchedRow 公开读取也必须校验适配器返回的 ID。
func TestGetPublicMismatchedRow(t *testing.T) {
	repo := &misroutedArticles{returned: articleRow(9, TypeNotice, ArticlePublished)}
	svc, err := NewArticleService(repo, categoryFixture(), fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc.GetPublic(context.Background(), 8)))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("读取错位应报 PLT_INTERNAL，实际 %v", err)
	}
}

// TestCreateNilCategoryRow 分类读取返回 (nil, nil) 也必须按不存在处理。
func TestCreateNilCategoryRow(t *testing.T) {
	cats := &nilCategory{}
	svc, err := NewArticleService(newMemArticles(), cats, fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	in := validArticleInput()
	in.CategoryID = ptrU64(9)
	requireValidationError(t, mustErr(svc.Create(context.Background(), in)), "分类返回 nil")
}

// nilCategory 返回 (nil, nil)。
type nilCategory struct{}

func (n *nilCategory) GetByID(context.Context, uint64) (*Category, error) { return nil, nil }
func (n *nilCategory) ListAll(context.Context) ([]Category, error)        { return nil, nil }

// TestListPublicNilCategoryRow 分类返回 (nil, nil) 时必须 404。
func TestListPublicNilCategoryRow(t *testing.T) {
	svc, err := NewArticleService(newMemArticles(), &nilCategory{}, fixedNow)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	requireNotFoundError(t,
		mustErr(svc.ListPublic(context.Background(), TypeNotice, ptrU64(9), 1, 20)),
		"分类返回 nil")
}

// TestListPublicCountErrorPropagates 计数错误必须向上传播。
func TestListPublicCountErrorPropagates(t *testing.T) {
	repo := newMemArticles()
	repo.countErr = errors.New("count down")
	svc := mustArticleService(t, repo, categoryFixture())
	if err := mustErr(svc.ListPublic(context.Background(), TypeNotice, nil, 1, 20)); !errors.Is(err, repo.countErr) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

// TestGetPathsRepoErrors 两个读取入口的仓储故障都必须保留原始原因。
func TestGetPathsRepoErrors(t *testing.T) {
	boom := errors.New("db down")
	repo := newMemArticles()
	repo.getErr = boom
	svc := mustArticleService(t, repo, categoryFixture())
	if _, err := svc.GetForAdmin(context.Background(), 1); !errors.Is(err, boom) {
		t.Fatalf("GetForAdmin 应保留原始原因，实际 %v", err)
	}
	if _, err := svc.ChangeStatus(context.Background(), 1, ArticlePublished, 42); !errors.Is(err, boom) {
		t.Fatalf("ChangeStatus 应保留原始原因，实际 %v", err)
	}
}

// TestListPublicCategoryRepoError 分类读取故障必须向上传播（不是伪装成 404）。
func TestListPublicCategoryRepoError(t *testing.T) {
	boom := errors.New("category db down")
	cats := &memCategories{getErr: boom}
	svc := mustArticleService(t, newMemArticles(), cats)
	err := mustErr(svc.ListPublic(context.Background(), TypeNotice, ptrU64(3), 1, 20))
	if !errors.Is(err, boom) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

// mustErr 取 (value, error) 两返回调用的错误部分；
// nil 时返回一个占位错误，让「期望失败」的断言以普通失败呈现而不是 panic。
//
// 泛型而不是为每个返回类型各写一份：本文件所有被测方法都是
// 「值 + error」的形状，一份 helper 足够。
func mustErr[T any](_ T, err error) error {
	if err == nil {
		return errors.New("期望报错，实际通过")
	}
	return err
}
