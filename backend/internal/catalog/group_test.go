package catalog

// 三级分组树组装的结构校验单测。
//
// 重点覆盖「脏数据不能静默通过」：旧库 parent_id 是裸 BIGINT 无外键，
// 孤儿与环都是真实可能出现的形态，且环会让递归组装栈溢出。因此每个
// 坏形态都必须被**明确报出并指到具体节点**，而不是返回一棵少了几支的树。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// memGroups 是 GroupRepository 的内存替身，可按需注入读取错误。
type memGroups struct {
	rows    []ProductGroup
	listErr error
}

func (m *memGroups) ListTree(context.Context) ([]ProductGroup, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	// 返回副本，防止被测代码改写替身里的数据而影响下一条断言。
	return append([]ProductGroup(nil), m.rows...), nil
}

// ptrGroupID 构造父指针字面量，避免每处都写局部变量。
func ptrGroupID(id uint64) *uint64 { return &id }

// groupNode 构造一个最小合法分组行。
//
// 一级分组不允许父指针，因此 level=1 时忽略传入的 parentID。
func groupNode(level uint8, id uint64, parentID *uint64, name string, sortOrder int32) ProductGroup {
	if level == 1 {
		parentID = nil
	}
	return ProductGroup{
		ID:        id,
		Level:     level,
		ParentID:  parentID,
		Name:      name,
		SortOrder: sortOrder,
		Visible:   true,
	}
}

// mustGroupService 构造被测服务，构造失败直接终止用例。
func mustGroupService(t *testing.T, repo GroupRepository) *GroupService {
	t.Helper()
	svc, err := NewGroupService(repo)
	if err != nil {
		t.Fatalf("构造 GroupService 失败: %v", err)
	}
	return svc
}

// groupTreeProblems 从错误链里取出结构问题清单。
func groupTreeProblems(t *testing.T, err error) []GroupProblem {
	t.Helper()
	var treeErr *GroupTreeError
	if !errors.As(err, &treeErr) {
		t.Fatalf("应返回 *GroupTreeError，实际 %T: %v", err, err)
	}
	return treeErr.Problems
}

// hasProblem 报告清单中是否存在指定分类与节点的问题。
func hasProblem(problems []GroupProblem, kind GroupProblemKind, level uint8, id uint64) bool {
	for _, p := range problems {
		if p.Kind == kind && p.Group.Level == level && p.Group.ID == id {
			return true
		}
	}
	return false
}

// TestNewGroupServiceRejectsNil nil 仓储必须拒绝构造（fail-closed）。
func TestNewGroupServiceRejectsNil(t *testing.T) {
	// 传 nil 不能经接口变量以外的路径绕过：这里直接字面 nil。
	if _, err := NewGroupService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// TestGroupServiceZeroValueRejected 零值服务不得可用。
func TestGroupServiceZeroValueRejected(t *testing.T) {
	var svc GroupService
	if _, err := svc.BuildTree(context.Background()); err == nil {
		t.Fatal("零值 GroupService 应报错而不是 panic")
	}
}

// TestGroupServiceBuildTreeRepoError 仓储错误必须向上传播并保留原因。
func TestGroupServiceBuildTreeRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc := mustGroupService(t, &memGroups{listErr: boom})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("仓储错误应向上传播")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

// TestBuildTreeHappyPath 三级结构、排序与父子归属。
func TestBuildTreeHappyPath(t *testing.T) {
	rows := []ProductGroup{
		groupNode(1, 1, nil, "云服务器", 2),
		groupNode(1, 2, nil, "游戏云", 1),
		groupNode(2, 10, ptrGroupID(1), "华东", 2),
		groupNode(2, 11, ptrGroupID(1), "华北", 1),
		groupNode(3, 100, ptrGroupID(10), "共享型", 1),
		groupNode(3, 101, ptrGroupID(10), "独享型", 1),
		groupNode(3, 102, ptrGroupID(11), "高主频", 1),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})

	tree, err := svc.BuildTree(context.Background())
	if err != nil {
		t.Fatalf("合法数据不应报错: %v", err)
	}
	if got := tree.Count(); got != len(rows) {
		t.Fatalf("节点数 = %d，期望 %d（不得丢节点）", got, len(rows))
	}
	if len(tree.Level1) != 2 {
		t.Fatalf("一级节点数 = %d，期望 2", len(tree.Level1))
	}
	// 一级按 sort_order 升序：游戏云(1) 在 云服务器(2) 之前。
	if tree.Level1[0].Group.Name != "游戏云" || tree.Level1[1].Group.Name != "云服务器" {
		t.Fatalf("一级排序错误：%q, %q", tree.Level1[0].Group.Name, tree.Level1[1].Group.Name)
	}
	cloud := tree.Level1[1]
	if len(cloud.Children) != 2 {
		t.Fatalf("云服务器的二级节点数 = %d，期望 2", len(cloud.Children))
	}
	// 二级按 sort_order：华北(1) 在 华东(2) 之前。
	if cloud.Children[0].Group.Name != "华北" || cloud.Children[1].Group.Name != "华东" {
		t.Fatalf("二级排序错误：%q, %q", cloud.Children[0].Group.Name, cloud.Children[1].Group.Name)
	}
	// sort_order 相同的三级节点（100 与 101 同为 1）按 ID 兜底。
	east := cloud.Children[1]
	if len(east.Children) != 2 {
		t.Fatalf("华东的三级节点数 = %d，期望 2", len(east.Children))
	}
	if east.Children[0].Group.ID != 100 || east.Children[1].Group.ID != 101 {
		t.Fatalf("三级同 sort_order 应按 ID 升序：%d, %d",
			east.Children[0].Group.ID, east.Children[1].Group.ID)
	}
	// 空 children 必须是空切片而不是 nil：JSON 形状不同。
	if east.Children[0].Group.Name != "共享型" {
		t.Fatalf("三级节点名 = %q", east.Children[0].Group.Name)
	}
	if tree.Level1[0].Children == nil {
		t.Fatal("无子节点时应返回空切片而不是 nil")
	}
}

// TestBuildTreeEmpty 空库返回空树而不是错误。
func TestBuildTreeEmpty(t *testing.T) {
	svc := mustGroupService(t, &memGroups{rows: []ProductGroup{}})
	tree, err := svc.BuildTree(context.Background())
	if err != nil {
		t.Fatalf("空数据不应报错: %v", err)
	}
	if tree == nil || len(tree.Level1) != 0 {
		t.Fatalf("应返回空树，实际 %+v", tree)
	}
	if tree.Count() != 0 {
		t.Fatalf("空树节点数应为 0，实际 %d", tree.Count())
	}
}

// TestBuildTreeOrphan 父分组不存在必须报孤儿，不能静默丢弃该节点。
func TestBuildTreeOrphan(t *testing.T) {
	rows := []ProductGroup{
		groupNode(1, 1, nil, "云服务器", 1),
		groupNode(2, 10, ptrGroupID(999), "孤儿二级", 1),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})

	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("孤儿节点应报错")
	}
	problems := groupTreeProblems(t, err)
	if !hasProblem(problems, GroupProblemOrphan, 2, 10) {
		t.Fatalf("应报出孤儿节点 level=2 id=10，实际问题 %v", problems)
	}
	// 孤儿必须指回它那个不存在的父 ID，便于运维直接定位。
	for _, p := range problems {
		if p.Kind == GroupProblemOrphan {
			if p.ParentID == nil || *p.ParentID != 999 {
				t.Fatalf("孤儿问题应带父 ID 999，实际 %+v", p)
			}
		}
	}
	// 文案必须带错误码，供 HTTP 层渲染 422。
	if code := errs.As(err); code == nil {
		t.Fatal("错误应可被 errs.As 提取为业务错误（带错误码）")
	}
}

// TestBuildTreeLevelMismatch 父节点存在但层级不对，必须报越级而不是当作合法挂载。
func TestBuildTreeLevelMismatch(t *testing.T) {
	rows := []ProductGroup{
		groupNode(1, 1, nil, "云服务器", 1),
		// 三级节点的父指针指向第 1 级的 id=1：父 id 确实存在，但三级分组的
		// 父必须来自第 2 级。若实现只按 ID 找父，这里会被悄悄接成「一级 →
		// 三级」的越级树，用户端分组层级就错了一级。
		groupNode(3, 30, ptrGroupID(1), "三级却挂到一级", 1),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})

	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("越级挂载应报错")
	}
	problems := groupTreeProblems(t, err)
	if !hasProblem(problems, GroupProblemLevelMismatch, 3, 30) {
		t.Fatalf("应报出越级挂载 level=3 id=30，实际问题 %v", problems)
	}
}

// TestBuildTreeSelfParent 父指针指向自身必须报错。
//
// 自指是环的最短形态：递归组装会立刻进入无限下钻。
func TestBuildTreeSelfParent(t *testing.T) {
	rows := []ProductGroup{
		groupNode(2, 10, ptrGroupID(10), "自指二级", 1),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})

	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("自指父指针应报错")
	}
	problems := groupTreeProblems(t, err)
	if !hasProblem(problems, GroupProblemSelfParent, 2, 10) {
		t.Fatalf("应报出自指 level=2 id=10，实际问题 %v", problems)
	}
}

// TestBuildTreeCycleDetected 两个节点互指成环必须报错且不挂起。
//
// 这是「为什么必须有环检测」的核心用例：若组装递归实现，此处会栈溢出。
func TestBuildTreeCycleDetected(t *testing.T) {
	rows := []ProductGroup{
		groupNode(2, 20, ptrGroupID(21), "环上二级", 1),
		groupNode(3, 21, ptrGroupID(20), "环上三级", 1),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})

	// 若实现退化成递归，这里会栈溢出而不是返回错误。
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("成环必须报错")
	}
	problems := groupTreeProblems(t, err)
	found := false
	for _, p := range problems {
		if p.Kind == GroupProblemCycle {
			found = true
			// 环的文案必须给出完整链路，否则运维不知道断哪条边。
			if !strings.Contains(p.Detail, "→") {
				t.Fatalf("环问题应给出链路，实际 %q", p.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("应报出环，实际问题 %v", problems)
	}
}

// TestBuildTreeCycleNotDuplicated 一个环只报一次，不能按环上每个节点各报一遍。
func TestBuildTreeCycleNotDuplicated(t *testing.T) {
	rows := []ProductGroup{
		groupNode(2, 20, ptrGroupID(21), "A", 1),
		groupNode(3, 21, ptrGroupID(20), "B", 1),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("成环必须报错")
	}
	count := 0
	for _, p := range groupTreeProblems(t, err) {
		if p.Kind == GroupProblemCycle {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("同一环应只报 1 次，实际 %d 次", count)
	}
}

// TestFindGroupCyclesLongChain 长链上的环也能被找出（迭代实现不得爆栈）。
func TestFindGroupCyclesLongChain(t *testing.T) {
	// 构造 1 ← 2 ← 3 ← ... ← 500 的边集，并让 1 指回 500 形成大环。
	const n = 500
	edges := make(map[GroupRef]GroupRef, n)
	refs := make([]GroupRef, 0, n)
	for id := uint64(1); id <= n; id++ {
		ref := GroupRef{Level: 3, ID: id}
		refs = append(refs, ref)
		next := id + 1
		if id == n {
			next = 1
		}
		edges[ref] = GroupRef{Level: 3, ID: next}
	}
	cycles := findGroupCycles(edges, refs)
	if len(cycles) != 1 {
		t.Fatalf("应找到 1 个环，实际 %d", len(cycles))
	}
	if len(cycles[0]) != n {
		t.Fatalf("环长 = %d，期望 %d", len(cycles[0]), n)
	}
}

// TestFindGroupCyclesAcyclic 无环边集必须返回空。
func TestFindGroupCyclesAcyclic(t *testing.T) {
	edges := map[GroupRef]GroupRef{
		{Level: 2, ID: 10}: {Level: 1, ID: 1},
		{Level: 3, ID: 20}: {Level: 2, ID: 10},
	}
	refs := []GroupRef{{Level: 1, ID: 1}, {Level: 2, ID: 10}, {Level: 3, ID: 20}}
	if cycles := findGroupCycles(edges, refs); len(cycles) != 0 {
		t.Fatalf("无环不应报环，实际 %v", cycles)
	}
}

// TestBuildTreeDuplicateID 同层级重复主键必须报错。
//
// 重复时父引用指向哪一行是未定义的，静默取其中一个会让挂载结果不稳定。
func TestBuildTreeDuplicateID(t *testing.T) {
	rows := []ProductGroup{
		groupNode(1, 1, nil, "云服务器", 1),
		groupNode(2, 10, ptrGroupID(1), "华东", 1),
		groupNode(2, 10, ptrGroupID(1), "华东副本", 2),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("重复主键应报错")
	}
	if !hasProblem(groupTreeProblems(t, err), GroupProblemDuplicateID, 2, 10) {
		t.Fatalf("应报出重复主键 level=2 id=10，实际 %v", groupTreeProblems(t, err))
	}
}

// TestBuildTreeInvalidRow 非法行（一级带父、二/三级缺父、层级越界）必须报错。
func TestBuildTreeInvalidRow(t *testing.T) {
	cases := []struct {
		name string
		row  ProductGroup
	}{
		{"一级带父", ProductGroup{ID: 1, Level: 1, ParentID: ptrGroupID(2), Name: "x"}},
		{"二级缺父", ProductGroup{ID: 2, Level: 2, Name: "x"}},
		{"三级缺父", ProductGroup{ID: 3, Level: 3, Name: "x"}},
		{"层级越界", ProductGroup{ID: 4, Level: 4, ParentID: ptrGroupID(1), Name: "x"}},
		{"层级为 0", ProductGroup{ID: 5, Level: 0, ParentID: ptrGroupID(1), Name: "x"}},
		{"ID 为 0", ProductGroup{ID: 0, Level: 1, Name: "x"}},
		{"名称为空", ProductGroup{ID: 6, Level: 1, Name: ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := mustGroupService(t, &memGroups{rows: []ProductGroup{tc.row}})
			_, err := svc.BuildTree(context.Background())
			if err == nil {
				t.Fatal("非法行应报错")
			}
			problems := groupTreeProblems(t, err)
			if !hasProblem(problems, GroupProblemInvalid, tc.row.Level, tc.row.ID) {
				t.Fatalf("应报出非法行 %+v，实际问题 %v", tc.row, problems)
			}
		})
	}
}

// TestBuildTreeCrossLevelSameID 三表同号不得串层级。
//
// 一级 id=5 与二级 id=5 是两个不同分组；二级节点的父指向 id=5 时必须解析到
// 一级那一行，而不是自己或另一个二级节点。
func TestBuildTreeCrossLevelSameID(t *testing.T) {
	rows := []ProductGroup{
		groupNode(1, 5, nil, "一级五号", 1),
		groupNode(2, 5, ptrGroupID(5), "二级五号", 1),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})
	tree, err := svc.BuildTree(context.Background())
	if err != nil {
		t.Fatalf("跨表同号不应被误判: %v", err)
	}
	if len(tree.Level1) != 1 || tree.Level1[0].Group.Name != "一级五号" {
		t.Fatalf("一级节点错误: %+v", tree.Level1)
	}
	if len(tree.Level1[0].Children) != 1 || tree.Level1[0].Children[0].Group.Name != "二级五号" {
		t.Fatalf("二级节点应挂在一级五号下: %+v", tree.Level1[0].Children)
	}
}

// TestBuildTreeReportsAllProblems 一次返回全部问题，而不是只报第一个。
//
// 脏数据往往成片出现；逐个报会让运维反复重跑。
func TestBuildTreeReportsAllProblems(t *testing.T) {
	rows := []ProductGroup{
		groupNode(2, 10, ptrGroupID(999), "孤儿一", 1),
		groupNode(2, 11, ptrGroupID(998), "孤儿二", 2),
		groupNode(3, 12, ptrGroupID(997), "孤儿三", 3),
	}
	svc := mustGroupService(t, &memGroups{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("应报错")
	}
	problems := groupTreeProblems(t, err)
	if len(problems) != 3 {
		t.Fatalf("应报出全部 3 处问题，实际 %d: %v", len(problems), problems)
	}
}

// TestGroupTreeErrorTruncatesMessage 文案限量但数据保留完整清单。
func TestGroupTreeErrorTruncatesMessage(t *testing.T) {
	total := maxReportedGroupProblems + 5
	rows := make([]ProductGroup, 0, total)
	// 计数器直接用目标类型递增，避免 int → uint64/int32 的有符号转换告警。
	id := uint64(100)
	sortOrder := int32(0)
	for range total {
		rows = append(rows, groupNode(2, id, ptrGroupID(999), "孤儿", sortOrder))
		id++
		sortOrder++
	}
	svc := mustGroupService(t, &memGroups{rows: rows})
	_, err := svc.BuildTree(context.Background())
	if err == nil {
		t.Fatal("应报错")
	}
	got := groupTreeProblems(t, err)
	if len(got) != total {
		t.Fatalf("Problems 应保留全部 %d 条，实际 %d", total, len(got))
	}
	if !strings.Contains(err.Error(), "另有 5 处问题未列出") {
		t.Fatalf("文案应说明被截断的条数，实际: %v", err)
	}
}

// TestGroupProblemString 单条问题文案包含分类、节点与父 ID。
func TestGroupProblemString(t *testing.T) {
	p := GroupProblem{
		Kind:     GroupProblemOrphan,
		Group:    GroupRef{Level: 2, ID: 10},
		ParentID: ptrGroupID(999),
		Detail:   "父分组可能已被删除",
	}
	text := p.String()
	for _, want := range []string{"孤儿", "level=2 id=10", "父分组 id=999", "已被删除"} {
		if !strings.Contains(text, want) {
			t.Errorf("文案 %q 缺少 %q", text, want)
		}
	}
}

// TestGroupTreeErrorNilSafe nil 接收者不得 panic（日志链可能拿到 nil）。
func TestGroupTreeErrorNilSafe(t *testing.T) {
	var e *GroupTreeError
	if e.Error() == "" {
		t.Fatal("nil 接收者的 Error() 应给出兜底文案")
	}
	if e.Unwrap() != nil {
		t.Fatal("nil 接收者的 Unwrap() 应为 nil")
	}
}
