package content

// 分类树组装的结构校验单测。
//
// 重点覆盖「脏数据不能静默通过」：parent_id 是裸 BIGINT 无跨行约束，
// 孤儿与环都是真实可能出现的形态，且环会让递归组装栈溢出。因此每个
// 坏形态都必须被**明确报出并指到具体节点**，而不是返回一棵少了几支的树。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// memCategories 是 CategoryRepository 的内存替身，可按需注入读取错误。
type memCategories struct {
	rows    []Category
	listErr error
	getErr  error
}

func (m *memCategories) ListAll(context.Context) ([]Category, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return append([]Category(nil), m.rows...), nil
}

func (m *memCategories) GetByID(_ context.Context, id uint64) (*Category, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.rows {
		if m.rows[i].ID == id {
			row := m.rows[i]
			return &row, nil
		}
	}
	return nil, ErrCategoryNotFound
}

// categoryRow 构造一个最小合法分类行。
//
// 根分类忽略 parentID（调用方传 nil 即可）；status 默认启用。
func categoryRow(id uint64, typ Type, parentID *uint64, name string, sortOrder int32) Category {
	return Category{
		ID:        id,
		Type:      typ,
		Name:      name,
		Slug:      "cat-" + itoaU64(id),
		Status:    CategoryEnabled,
		SortOrder: sortOrder,
		ParentID:  parentID,
	}
}

func mustCategoryService(t *testing.T, repo CategoryRepository) *CategoryService {
	t.Helper()
	svc, err := NewCategoryService(repo)
	if err != nil {
		t.Fatalf("构造 CategoryService 失败: %v", err)
	}
	return svc
}

// categoryTreeProblems 从错误链里取出结构问题清单。
func categoryTreeProblems(t *testing.T, err error) []CategoryProblem {
	t.Helper()
	var treeErr *CategoryTreeError
	if !errors.As(err, &treeErr) {
		t.Fatalf("应返回 *CategoryTreeError，实际 %T: %v", err, err)
	}
	return treeErr.Problems
}

// hasCategoryProblem 报告清单中是否存在指定分类与节点的问题。
func hasCategoryProblem(problems []CategoryProblem, kind CategoryProblemKind, id uint64) bool {
	for _, p := range problems {
		if p.Kind == kind && p.CategoryID == id {
			return true
		}
	}
	return false
}

func TestNewCategoryServiceRejectsNil(t *testing.T) {
	if _, err := NewCategoryService(nil); err == nil {
		t.Fatal("nil 仓储应拒绝构造（fail-closed）")
	}
}

func TestCategoryServiceZeroValueRejected(t *testing.T) {
	var svc CategoryService
	if _, err := svc.BuildTree(context.Background()); err == nil {
		t.Fatal("零值 CategoryService 应报错而不是 panic")
	}
	if _, err := svc.ListEnabled(context.Background(), TypeNotice); err == nil {
		t.Fatal("零值 CategoryService 的 ListEnabled 应报错")
	}
}

func TestCategoryServiceBuildTreeRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc := mustCategoryService(t, &memCategories{listErr: boom})
	_, err := svc.BuildTree(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

func TestBuildCategoryTreeHappy(t *testing.T) {
	rows := []Category{
		categoryRow(1, TypeNotice, nil, "平台公告", 2),
		categoryRow(2, TypeNotice, nil, "活动公告", 1),
		categoryRow(10, TypeNotice, ptrU64(1), "维护", 2),
		categoryRow(11, TypeNotice, ptrU64(1), "升级", 1),
		categoryRow(100, TypeNotice, ptrU64(10), "计划内维护", 1),
		categoryRow(200, TypeHelp, nil, "账号问题", 1),
		categoryRow(201, TypeHelp, ptrU64(200), "登录", 1),
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})

	tree, err := svc.BuildTree(context.Background())
	if err != nil {
		t.Fatalf("合法数据不应报错: %v", err)
	}
	if got := tree.Count(); got != len(rows) {
		t.Fatalf("节点数 = %d，期望 %d（不得丢节点）", got, len(rows))
	}
	// 类型隔离：两个根列表互不混入
	if len(tree.Notice) != 2 || len(tree.Help) != 1 {
		t.Fatalf("根节点数 notice=%d help=%d，期望 2/1", len(tree.Notice), len(tree.Help))
	}
	// 一级按 sort_order：活动公告(1) 在 平台公告(2) 之前
	if tree.Notice[0].Category.Name != "活动公告" || tree.Notice[1].Category.Name != "平台公告" {
		t.Fatalf("公告根排序错误：%q, %q", tree.Notice[0].Category.Name, tree.Notice[1].Category.Name)
	}
	platform := tree.Notice[1]
	if len(platform.Children) != 2 {
		t.Fatalf("平台公告的子节点数 = %d，期望 2", len(platform.Children))
	}
	// 二级按 sort_order：升级(1) 在 维护(2) 之前
	if platform.Children[0].Category.Name != "升级" || platform.Children[1].Category.Name != "维护" {
		t.Fatalf("二级排序错误：%q, %q", platform.Children[0].Category.Name, platform.Children[1].Category.Name)
	}
	// 三级挂在 维护 下
	maintenance := platform.Children[1]
	if len(maintenance.Children) != 1 || maintenance.Children[0].Category.ID != 100 {
		t.Fatalf("三级挂载错误：%+v", maintenance.Children)
	}
	// 空 Children 必须是空切片而不是 nil（JSON 形状不同）
	if tree.Help[0].Children[0].Children == nil {
		t.Fatal("无子节点时应为空切片而不是 nil")
	}
}

func TestBuildCategoryTreeEmpty(t *testing.T) {
	svc := mustCategoryService(t, &memCategories{rows: nil})
	tree, err := svc.BuildTree(context.Background())
	if err != nil {
		t.Fatalf("空数据不应报错: %v", err)
	}
	if tree == nil || tree.Count() != 0 {
		t.Fatalf("应返回空树，实际 %+v", tree)
	}
}

func TestBuildCategoryTreeOrphan(t *testing.T) {
	rows := []Category{
		categoryRow(1, TypeNotice, nil, "根", 1),
		categoryRow(10, TypeNotice, ptrU64(999), "孤儿", 1),
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("孤儿应报错")
	}
	problems := categoryTreeProblems(t, err)
	if !hasCategoryProblem(problems, CategoryProblemOrphan, 10) {
		t.Fatalf("应报出孤儿 id=10，实际 %v", problems)
	}
	for _, p := range problems {
		if p.Kind == CategoryProblemOrphan && (p.ParentID == nil || *p.ParentID != 999) {
			t.Fatalf("孤儿问题应带父 ID 999，实际 %+v", p)
		}
	}
	// 文案必须能提取到业务错误码，供 HTTP 层渲染
	if errs.As(err) == nil {
		t.Fatal("错误应可被 errs.As 提取为业务错误")
	}
}

func TestBuildCategoryTreeSelfParent(t *testing.T) {
	rows := []Category{
		categoryRow(5, TypeNotice, ptrU64(5), "自指", 1),
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("自指应报错")
	}
	if !hasCategoryProblem(categoryTreeProblems(t, err), CategoryProblemSelfParent, 5) {
		t.Fatalf("应报出自指 id=5，实际 %v", err)
	}
}

func TestBuildCategoryTreeCycleDetected(t *testing.T) {
	// 20 → 21 → 20：若组装退化成递归，此处会栈溢出而不是返回错误。
	rows := []Category{
		categoryRow(20, TypeNotice, ptrU64(21), "A", 1),
		categoryRow(21, TypeNotice, ptrU64(20), "B", 1),
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("成环必须报错")
	}
	found := false
	for _, p := range categoryTreeProblems(t, err) {
		if p.Kind == CategoryProblemCycle {
			found = true
			// 环的文案必须给出完整链路，否则运维不知道断哪条边
			if !strings.Contains(p.Detail, "→") {
				t.Fatalf("环问题应给出链路，实际 %q", p.Detail)
			}
		}
	}
	if !found {
		t.Fatal("应报出环")
	}
}

func TestBuildCategoryTreeCycleReportedOnce(t *testing.T) {
	rows := []Category{
		categoryRow(20, TypeNotice, ptrU64(21), "A", 1),
		categoryRow(21, TypeNotice, ptrU64(20), "B", 1),
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("成环必须报错")
	}
	count := 0
	for _, p := range categoryTreeProblems(t, err) {
		if p.Kind == CategoryProblemCycle {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("同一环应只报 1 次，实际 %d 次", count)
	}
}

func TestBuildCategoryTreeTypeMismatch(t *testing.T) {
	// 帮助分类挂在公告分类下：两套导航会互相串页。
	rows := []Category{
		categoryRow(1, TypeNotice, nil, "公告根", 1),
		categoryRow(2, TypeHelp, ptrU64(1), "错挂的帮助分类", 1),
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("父子类型不一致应报错")
	}
	if !hasCategoryProblem(categoryTreeProblems(t, err), CategoryProblemTypeMismatch, 2) {
		t.Fatalf("应报出类型不符 id=2，实际 %v", err)
	}
}

func TestBuildCategoryTreeDuplicateID(t *testing.T) {
	rows := []Category{
		categoryRow(1, TypeNotice, nil, "第一行", 1),
		categoryRow(1, TypeNotice, nil, "重复行", 2),
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("重复主键应报错")
	}
	if !hasCategoryProblem(categoryTreeProblems(t, err), CategoryProblemDuplicateID, 1) {
		t.Fatalf("应报出重复主键 id=1，实际 %v", err)
	}
}

func TestBuildCategoryTreeInvalidRow(t *testing.T) {
	bad := categoryRow(9, TypeNotice, nil, "坏行", 1)
	bad.Slug = "Bad Slug"
	rows := []Category{
		categoryRow(1, TypeNotice, nil, "正常", 1),
		bad,
	}
	svc := mustCategoryService(t, &memCategories{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("非法行应报错")
	}
	if !hasCategoryProblem(categoryTreeProblems(t, err), CategoryProblemInvalid, 9) {
		t.Fatalf("应报出行非法 id=9，实际 %v", err)
	}
}

func TestFindCategoryCyclesLongChain(t *testing.T) {
	// 1 ← 2 ← ... ← 500，并让 1 指回 500 形成大环（迭代实现不得爆栈）。
	const n = 500
	edges := make(map[uint64]uint64, n)
	ids := make([]uint64, 0, n)
	for id := uint64(1); id <= n; id++ {
		ids = append(ids, id)
		next := id + 1
		if id == n {
			next = 1
		}
		edges[id] = next
	}
	cycles := findCategoryCycles(edges, ids)
	if len(cycles) != 1 {
		t.Fatalf("应找到 1 个环，实际 %d", len(cycles))
	}
	if len(cycles[0]) != n {
		t.Fatalf("环长应为 %d，实际 %d", n, len(cycles[0]))
	}
}

func TestFindCategoryCyclesNoEdges(t *testing.T) {
	if cycles := findCategoryCycles(nil, []uint64{1, 2}); cycles != nil {
		t.Fatalf("无边集应返回 nil，实际 %v", cycles)
	}
}

// TestCategoryTreeErrorNilSafe nil 接收者不能 panic（日志链/defer 场景）。
func TestCategoryTreeErrorNilSafe(t *testing.T) {
	var e *CategoryTreeError
	if e.Error() == "" {
		t.Fatal("nil 错误也应有兜底文案")
	}
	if e.Unwrap() != nil {
		t.Fatal("nil 错误的 Unwrap 应为 nil")
	}
}

// TestCategoryTreeProblemTruncation 问题过多时数据留全、文案限量。
func TestCategoryTreeProblemTruncation(t *testing.T) {
	problems := make([]CategoryProblem, 0, maxReportedCategoryProblems+5)
	for i := 0; i < maxReportedCategoryProblems+5; i++ {
		problems = append(problems, CategoryProblem{
			Kind: CategoryProblemOrphan,
			// i 由 0 起递增且上限远小于 MaxUint64，转换安全；
			// 这里的 ID 只用于文案去重，不参与任何索引。
			CategoryID: uint64(i + 1), //nolint:gosec // G115: i 有界（<= maxReportedCategoryProblems+5）
			Detail:     "父分类不存在",
		})
	}
	err := newCategoryTreeError(problems)
	if len(err.Problems) != len(problems) {
		t.Fatalf("Problems 应保留全部 %d 条，实际 %d", len(problems), len(err.Problems))
	}
	if !strings.Contains(err.Error(), "另有 5 处问题未列出") {
		t.Fatalf("文案应提示未列出的条数，实际 %q", err.Error())
	}
}

// ── ListEnabled ──

func TestListEnabledFiltersAndSorts(t *testing.T) {
	rows := []Category{
		categoryRow(1, TypeNotice, nil, "公告A", 2),
		categoryRow(2, TypeNotice, nil, "公告B", 1),
		categoryRow(3, TypeHelp, nil, "帮助A", 1),
	}
	disabled := categoryRow(4, TypeNotice, nil, "停用公告", 0)
	disabled.Status = CategoryDisabled
	rows = append(rows, disabled)

	svc := mustCategoryService(t, &memCategories{rows: rows})
	got, err := svc.ListEnabled(context.Background(), TypeNotice)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应只返回 2 条启用的公告分类，实际 %d", len(got))
	}
	if got[0].ID != 2 || got[1].ID != 1 {
		t.Fatalf("应按 sort_order 升序（2 在 1 前），实际 %d, %d", got[0].ID, got[1].ID)
	}
}

func TestListEnabledRejectsBadType(t *testing.T) {
	svc := mustCategoryService(t, &memCategories{})
	_, err := svc.ListEnabled(context.Background(), "blog")
	requireValidationError(t, err, "非法内容类型")
}

func TestListEnabledRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc := mustCategoryService(t, &memCategories{listErr: boom})
	_, err := svc.ListEnabled(context.Background(), TypeNotice)
	if !errors.Is(err, boom) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

// ── Category.Validate（行级校验） ──

func TestCategoryValidateHappy(t *testing.T) {
	row := categoryRow(1, TypeNotice, nil, "平台公告", 1)
	if err := row.Validate(); err != nil {
		t.Fatalf("合法分类不应报错: %v", err)
	}
	desc := "描述"
	row.Description = &desc
	if err := row.Validate(); err != nil {
		t.Fatalf("带描述的分类不应报错: %v", err)
	}
}

func TestCategoryValidateRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Category)
	}{
		{"ID 为 0", func(c *Category) { c.ID = 0 }},
		{"内容类型为空", func(c *Category) { c.Type = "" }},
		{"内容类型非法", func(c *Category) { c.Type = "blog" }},
		{"名称为空", func(c *Category) { c.Name = "" }},
		{"名称只有空白", func(c *Category) { c.Name = "   " }},
		{"名称超长", func(c *Category) { c.Name = strings.Repeat("分", maxCategoryNameRunes+1) }},
		{"名称含控制字符", func(c *Category) { c.Name = "公告\n第二行" }},
		{"slug 为空", func(c *Category) { c.Slug = "" }},
		{"slug 含大写", func(c *Category) { c.Slug = "Cat" }},
		{"slug 超长", func(c *Category) { c.Slug = strings.Repeat("a", maxCategorySlugLen+1) }},
		{"状态非法", func(c *Category) { c.Status = CategoryStatus("paused") }},
		{"描述为空串（应传 null）", func(c *Category) { c.Description = ptrStr("") }},
		{"描述超长", func(c *Category) {
			c.Description = ptrStr(strings.Repeat("d", maxCategoryDescRunes+1))
		}},
		{"父分类 ID 为 0", func(c *Category) { c.ParentID = ptrU64(0) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := categoryRow(1, TypeNotice, nil, "平台公告", 1)
			tc.mutate(&row)
			requireValidationError(t, row.Validate(), tc.name)
		})
	}
}

func TestCategoryValidateNilSafe(t *testing.T) {
	var c *Category
	if err := c.Validate(); err == nil {
		t.Fatal("nil 分类应报错而不是 panic")
	}
}

// TestCategoryProblemsSortedStable 同一份脏数据每次报出的顺序必须一致。
//
// 输入顺序不同但内容相同的两份数据，问题清单顺序必须相同：
// 运维按清单逐条修，顺序忽然变化会让人怀疑「是不是又多了一处」。
func TestCategoryProblemsSortedStable(t *testing.T) {
	makeRows := func(reverse bool) []Category {
		rows := []Category{
			categoryRow(30, TypeNotice, ptrU64(999), "孤儿B", 1),
			categoryRow(20, TypeNotice, ptrU64(888), "孤儿A", 1),
			categoryRow(10, TypeNotice, ptrU64(10), "自指", 1),
		}
		if reverse {
			for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
		return rows
	}
	svcA := mustCategoryService(t, &memCategories{rows: makeRows(false)})
	svcB := mustCategoryService(t, &memCategories{rows: makeRows(true)})
	_, errA := svcA.BuildTree(context.Background())
	_, errB := svcB.BuildTree(context.Background())
	if errA == nil || errB == nil {
		t.Fatal("两份脏数据都应报错")
	}
	if errA.Error() != errB.Error() {
		t.Fatalf("问题清单顺序应稳定：\nA: %s\nB: %s", errA.Error(), errB.Error())
	}
	problems := categoryTreeProblems(t, errA)
	// 排序键是 (CategoryID, Kind)：10、20、30
	if problems[0].CategoryID != 10 || problems[1].CategoryID != 20 || problems[2].CategoryID != 30 {
		t.Fatalf("问题应按分类 ID 升序，实际 %+v", problems)
	}
}

// TestCategoryTreeNilCount nil 树的 Count 应为 0 而不是 panic。
func TestCategoryTreeNilCount(t *testing.T) {
	var tree *CategoryTree
	if got := tree.Count(); got != 0 {
		t.Fatalf("nil 树的 Count 应为 0，实际 %d", got)
	}
}

// TestCategoryProblemUnknownKindFallsBack 未登记的问题分类退化为英文码，
// 而不是让整条错误文案变成空标签。
func TestCategoryProblemUnknownKindFallsBack(t *testing.T) {
	p := CategoryProblem{Kind: CategoryProblemKind("future_kind"), CategoryID: 7}
	if got := p.String(); !strings.Contains(got, "future_kind") {
		t.Fatalf("未知分类应显示英文码，实际 %q", got)
	}
	// 带父 ID 与详情的形态
	pid := uint64(3)
	p.ParentID = &pid
	p.Detail = "补充"
	if got := p.String(); !strings.Contains(got, "父分类 id=3") || !strings.Contains(got, "补充") {
		t.Fatalf("文案应包含父 ID 与详情，实际 %q", got)
	}
}

// TestAppendCategoryRootUnknownType 未知内容类型返回 false（由调用方报实现缺陷）。
func TestAppendCategoryRootUnknownType(t *testing.T) {
	tree := &CategoryTree{}
	node := &CategoryNode{Category: categoryRow(1, TypeNotice, nil, "x", 1)}
	if appendCategoryRoot(tree, Type("blog"), node) {
		t.Fatal("未知类型应返回 false")
	}
	if len(tree.Notice) != 0 || len(tree.Help) != 0 {
		t.Fatal("未知类型不得被塞进任一列表")
	}
}

// TestCategoryProblemsSecondarySortKey 同一分类的多条问题按问题种类排第二键。
func TestCategoryProblemsSecondarySortKey(t *testing.T) {
	a := CategoryProblem{Kind: CategoryProblemSelfParent, CategoryID: 5}
	b := CategoryProblem{Kind: CategoryProblemTypeMismatch, CategoryID: 5}
	if got := compareCategoryProblems(a, b); got >= 0 {
		t.Fatalf("同 ID 时应按 Kind 升序（self_parent < type_mismatch），实际 %d", got)
	}
	if got := compareCategoryProblems(b, a); got <= 0 {
		t.Fatalf("反向比较应为正，实际 %d", got)
	}
}

// TestListEnabledEmptyNotNil 空结果必须是空切片而不是 nil。
func TestListEnabledEmptyNotNil(t *testing.T) {
	svc := mustCategoryService(t, &memCategories{rows: []Category{
		categoryRow(1, TypeHelp, nil, "帮助", 1),
	}})
	got, err := svc.ListEnabled(context.Background(), TypeNotice)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if got == nil {
		t.Fatal("空结果应为非 nil 空切片")
	}
}
