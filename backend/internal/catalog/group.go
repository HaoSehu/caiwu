package catalog

// 商品三级分组树的组装与结构校验（能力项 C-CAT-010~012）。
//
// 三张源表（catalog_first/second/third_product_groups）的父子关系是裸 BIGINT
// 指针、没有指向自身的约束，历史数据完全可能因为误操作留下「父分组不存在」
// 「父指针自指」「父子成环」的脏行。递归组装遇到环会一路下钻直到栈耗尽，
// 而崩溃点离真正的问题行很远，排障成本极高。
//
// 因此本文件的原则：
//  1. 先做全量结构校验（行非法 / 主键重复 / 孤儿 / 越级 / 自指 / 成环），
//     有任何问题就一次性列出并拒绝组装——不静默丢弃坏节点，也不「修一轮、
//     跑一轮、再发现下一处」；
//  2. 环检测走显式边集而非递归，遍历深度由数据量封顶，坏数据只会报错不会爆栈；
//  3. 校验与组装都是纯函数：不读库、不取时钟，单测不需要数据库。
//
// 「环到底能不能出现」：若严格按三张源表各自的父列读数据（二级的父列指向
// 一级、三级的父列指向二级），边永远指向上一级，不可能成环。但迁移目标是
// 单表 `catalog_product_groups`（level=1/2/3，parent_id 自引用，见
// MIGRATION-MAP.md §商品），ETL 回填 Level 出错、或有人手工把 parent_id 指到
// 同级节点后，任意方向的边都能出现。所以父指针解析与环检测都按**通用有向图**
// 实现，不依赖「层级一定递减」这个未经约束的假设；环检测也能被单测直接驱动。

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// maxReportedGroupProblems 是错误文案里最多列出的问题条数。
//
// 只截断**文案**，不截断 GroupTreeError.Problems：脏行上万条时把节点清单全
// 塞进一个错误串既撑爆响应体又没人看得完，但调用方仍需要完整清单来做修复
// 工单，所以数据留全、文案限量。
const maxReportedGroupProblems = 20

// GroupRef 唯一定位一个分组行。
//
// 为什么必须带 Level：三张源表各自 AUTO_INCREMENT，同一个数字 ID 完全可能
// 在一级与二级分组里同时出现（两侧都从 1 开始）。只按 ID 建索引会把两个不同
// 分组当成同一行，父引用就会串到别的层级上。
type GroupRef struct {
	// Level 是分组层级：1/2/3 依次对应三张源表
	Level uint8
	// ID 是该层级源表内的自增主键
	ID uint64
}

// String 输出便于日志与错误文案定位的文本形式。
func (r GroupRef) String() string { return fmt.Sprintf("level=%d id=%d", r.Level, r.ID) }

// GroupProblemKind 是分组树结构问题的分类。
//
// 分类而不是只给一句「结构非法」：不同分类的修复动作完全不同——孤儿要改父
// 指针或补建父分组，重复主键要合并/改号，环要先断开一条边。混成一个码会让
// 运维在几百行数据里再做一次分类。
type GroupProblemKind string

const (
	// GroupProblemInvalid 分组行自身不合法（主键为 0、层级非法、名称为空、
	// 一级分组带父节点、二/三级缺父节点等）
	GroupProblemInvalid GroupProblemKind = "invalid"
	// GroupProblemDuplicateID 同层级出现重复主键，父引用无法判定指向哪一行
	GroupProblemDuplicateID GroupProblemKind = "duplicate_id"
	// GroupProblemOrphan 父分组 ID 在任何层级都不存在（孤儿节点）
	GroupProblemOrphan GroupProblemKind = "orphan"
	// GroupProblemLevelMismatch 父分组 ID 存在，但不在第 Level-1 级（越级挂载）
	GroupProblemLevelMismatch GroupProblemKind = "level_mismatch"
	// GroupProblemSelfParent 父指针解析后指向节点自身
	GroupProblemSelfParent GroupProblemKind = "self_parent"
	// GroupProblemCycle 父子指针首尾相连成环
	GroupProblemCycle GroupProblemKind = "cycle"
)

// groupProblemLabels 是问题分类的中文文案。
//
// 用映射而不是 switch：新增分类时漏写标签只会退化成英文码，而不会让编译期
// 检查挡住整批构建。
var groupProblemLabels = map[GroupProblemKind]string{
	GroupProblemInvalid:       "分组行自身非法",
	GroupProblemDuplicateID:   "同层级主键重复",
	GroupProblemOrphan:        "父分组不存在（孤儿节点）",
	GroupProblemLevelMismatch: "父分组层级不匹配（越级挂载）",
	GroupProblemSelfParent:    "父指针指向自身",
	GroupProblemCycle:         "父子指针成环",
}

// GroupProblem 描述一个具体的结构问题，供运维按节点逐条修复。
type GroupProblem struct {
	// Kind 是问题分类
	Kind GroupProblemKind
	// Group 是出问题的分组行
	Group GroupRef
	// ParentID 是相关的父引用（孤儿/越级/自指时非 nil；成环时为 nil，环在 Detail 里）
	ParentID *uint64
	// Detail 是面向运维的补充说明（中文，可指出环的完整链路）
	Detail string
}

// String 拼出单条问题的一行文案。
func (p GroupProblem) String() string {
	label, ok := groupProblemLabels[p.Kind]
	if !ok {
		label = string(p.Kind)
	}
	text := label + "：" + p.Group.String()
	if p.ParentID != nil {
		text += fmt.Sprintf("（父分组 id=%d）", *p.ParentID)
	}
	if p.Detail != "" {
		text += "；" + p.Detail
	}
	return text
}

// GroupTreeError 汇总一次组装中发现的全部结构问题。
//
// 之所以不「遇到第一个问题就返回」：一次 GET /product_groups/tree 就应让运维
// 看到全部坏行，否则脏数据多时每修一处都要重跑一次，几乎无法收敛。
//
// 它通过 Unwrap 暴露业务错误码，HTTP 层用 errs.From 即可渲染 problem+json。
// 错误码选 CAT_ATTRIBUTE_INVALID（422）而不是 PLT_INTERNAL 的原因：problem.go
// 对 PLT_INTERNAL 会清空 detail，而本错误的价值全在逐节点清单。专用码
// （如 CAT_GROUP_TREE_INVALID）登记后应替换这里。
type GroupTreeError struct {
	// Problems 是全部问题（未截断），调用方可逐条展示或落成修复工单
	Problems []GroupProblem
	// business 是供 HTTP 层提取状态码的错误，只构造一次以保证 Unwrap 稳定
	business *errs.Error
}

// newGroupTreeError 汇总问题并生成对外文案。
func newGroupTreeError(problems []GroupProblem) *GroupTreeError {
	listed := problems
	if len(listed) > maxReportedGroupProblems {
		listed = listed[:maxReportedGroupProblems]
	}
	parts := make([]string, 0, len(listed))
	for i := range listed {
		parts = append(parts, listed[i].String())
	}
	detail := fmt.Sprintf("商品分组结构异常，共 %d 处，无法组装三级分组树：", len(problems)) +
		strings.Join(parts, "；")
	if rest := len(problems) - len(listed); rest > 0 {
		detail += fmt.Sprintf("；另有 %d 处问题未列出", rest)
	}
	return &GroupTreeError{
		Problems: slices.Clone(problems),
		business: errs.New(errs.CodeCATGroupTreeInvalid, detail),
	}
}

// Error 返回业务错误文案；nil 接收者不 panic（便于日志链与 defer 场景）。
func (e *GroupTreeError) Error() string {
	if e == nil || e.business == nil {
		return "catalog: 商品分组结构异常"
	}
	return e.business.Error()
}

// Unwrap 暴露业务错误，使 errors.As / errs.As 能取到错误码。
func (e *GroupTreeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.business
}

// GroupRepository 是分组读取的持久化契约。
//
// 适配器必须把三张源表合并成一个扁平列表，并填好 Level / ParentID：
//   - level=1：ParentID 必须为 nil；
//   - level=2：ParentID 指向上级分组；
//   - level=3：ParentID 指向上级分组。
//
// 父指针按 (Level-1, ID) 优先解析；若该处不存在而同一 ID 出现在别的层级，
// 会作为「越级挂载」报出来，不会静默串到别的层级上。
//
// 返回顺序不限：组装时会按 (sort_order, id) 重排，避免同一份数据因库的默认
// 顺序不同而在两端呈现不同次序。
type GroupRepository interface {
	// ListTree 返回全部分组行（含层级与父指针）；无数据时返回空切片即可。
	ListTree(ctx context.Context) ([]ProductGroup, error)
}

// GroupService 是商品分组树的用例层。
type GroupService struct {
	repo GroupRepository
}

// NewGroupService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等到第一次 BuildTree 才 panic。
// 漏注入依赖属于装配错误，必须在启动阶段暴露（cmd/ 的构造链会立刻失败）。
func NewGroupService(repo GroupRepository) (*GroupService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: GroupRepository 不能为 nil（服务装配缺失）")
	}
	return &GroupService{repo: repo}, nil
}

// BuildTree 读取全部分组并组装三级树。
//
// 结构有任何问题（孤儿 / 越级 / 重复主键 / 自指 / 成环 / 行非法）都返回
// *GroupTreeError，其中携带全部问题节点；绝不「跳过坏节点继续组装」——
// 那样用户端会看到一棵凭空少了几个分类的树，而且没人知道少了什么。
func (s *GroupService) BuildTree(ctx context.Context) (*GroupTree, error) {
	// 零值 GroupService 不可能持有仓储，放行只会换来 nil 解引用 panic。
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: GroupService 未初始化（必须用 NewGroupService 构造）")
	}
	rows, err := s.repo.ListTree(ctx)
	if err != nil {
		return nil, fmt.Errorf("catalog: 读取商品分组失败: %w", err)
	}
	return buildGroupTree(rows)
}

// GroupTree 是校验通过后组装出的三级分组树。
//
// 用三层具体节点类型而不是「通用 children 切片」：层级越级在下游就成了无法
// 表达的状态，调用方不必也不应再校验一次深度。
type GroupTree struct {
	// Level1 是一级分组节点，已按 (sort_order, id) 升序
	Level1 []*GroupNode1
}

// GroupNode1 是一级分组节点。
type GroupNode1 struct {
	Group    ProductGroup
	Children []*GroupNode2
}

// GroupNode2 是二级分组节点。
type GroupNode2 struct {
	Group    ProductGroup
	Children []*GroupNode3
}

// GroupNode3 是三级分组节点（商品直接挂在这一层，没有下级分组）。
type GroupNode3 struct {
	Group ProductGroup
}

// Count 返回树中分组节点总数（一级 + 二级 + 三级），供调用方做完整性自检。
func (t *GroupTree) Count() int {
	if t == nil {
		return 0
	}
	n := 0
	for _, l1 := range t.Level1 {
		n++
		for _, l2 := range l1.Children {
			n++
			n += len(l2.Children)
		}
	}
	return n
}

// groupIndex 是扁平列表的 (Level, ID) 索引。
//
// levelsByID 单独维护「某个 ID 在哪些层级出现过」：它让「父分组不存在」与
// 「父分组在错误的层级」能被区分开，也让解析在跨层级同号时保持确定性。
type groupIndex struct {
	rows       map[GroupRef]*ProductGroup
	levelsByID map[uint64][]uint8
	refs       []GroupRef
}

// buildGroupTree 是纯函数版的组装逻辑：不读库、不取时钟。
//
// 阶段严格分开：先「逐行校验 + 建索引」，再「解析父指针并收集问题」，
// 最后「组装」。组装只在校验零问题时进行，因此装配路径里不需要处理
// 「父节点可能不存在」的分支——分支越多越容易漏掉某条静默丢弃。
func buildGroupTree(rows []ProductGroup) (*GroupTree, error) {
	index, problems := newGroupIndex(rows)

	// ── 阶段 2：解析父指针，收集孤儿 / 越级 / 自指 / 环 ──
	// edges 是「子 → 父」的有向边集，覆盖所有能解析出来的父引用（含层级
	// 不匹配的边）：环检测看的是指针关系本身，不先按层级过滤，否则被标错
	// Level 的环会退化成一堆「越级」而看不出真正危险的形状。
	edges := make(map[GroupRef]GroupRef, len(index.refs))
	for _, ref := range index.refs {
		row := index.rows[ref]
		if row.ParentID == nil {
			// 一级分组没有父节点；Validate 已保证只有一级可以没有父。
			continue
		}
		parent, found := index.resolveParent(ref, *row.ParentID)
		switch {
		case !found:
			problems = append(problems, GroupProblem{
				Kind:     GroupProblemOrphan,
				Group:    ref,
				ParentID: row.ParentID,
				Detail:   "父分组 ID 在全部层级都不存在（父分组可能已被删除）",
			})
			continue
		case parent == ref:
			problems = append(problems, GroupProblem{
				Kind:     GroupProblemSelfParent,
				Group:    ref,
				ParentID: row.ParentID,
				Detail:   "父指针指向自身，递归组装会无限下钻",
			})
			continue
		case parent.Level != ref.Level-1:
			problems = append(problems, GroupProblem{
				Kind:     GroupProblemLevelMismatch,
				Group:    ref,
				ParentID: row.ParentID,
				Detail: fmt.Sprintf("父分组位于第 %d 级（该 id 出现在第 %s 级），而第 %d 级分组的父必须来自第 %d 级",
					parent.Level, formatLevels(index.levelsByID[*row.ParentID]), ref.Level, ref.Level-1),
			})
		}
		edges[ref] = parent
	}

	// 环检测：即使在畸形数据上也能在 O(节点数) 内终止，不会爆栈。
	for _, cycle := range findGroupCycles(edges, index.refs) {
		problems = append(problems, GroupProblem{
			Kind:   GroupProblemCycle,
			Group:  cycle[0],
			Detail: "父子指针成环：" + formatGroupChain(cycle),
		})
	}

	if len(problems) > 0 {
		// 排序只为让错误文案稳定：map 遍历顺序随机，同一份脏数据每次报出的
		// 次序不同会让运维误以为「又多了一处」。
		slices.SortStableFunc(problems, compareGroupProblems)
		return nil, newGroupTreeError(problems)
	}

	// ── 阶段 3：组装（此时结构已保证合法） ──
	levelRows := [4][]*ProductGroup{} // 下标即层级，1..3 有效
	for _, ref := range index.refs {
		levelRows[ref.Level] = append(levelRows[ref.Level], index.rows[ref])
	}
	// 每层先按 (sort_order, id) 排好，再按父挂载，子节点顺序自动稳定，
	// 不需要给每个 children 单独再排一次。
	for level := 1; level <= 3; level++ {
		slices.SortFunc(levelRows[level], compareGroupRows)
	}

	tree := &GroupTree{Level1: make([]*GroupNode1, 0, len(levelRows[1]))}
	firstByID := make(map[uint64]*GroupNode1, len(levelRows[1]))
	for _, row := range levelRows[1] {
		// Children 初始化为空切片而不是 nil：JSON 里 `[]` 与 `null` 是两种形状，
		// 后者会让前端 `.map` 直接崩掉。
		node := &GroupNode1{Group: *row, Children: make([]*GroupNode2, 0)}
		tree.Level1 = append(tree.Level1, node)
		firstByID[row.ID] = node
	}
	secondByID := make(map[uint64]*GroupNode2, len(levelRows[2]))
	for _, row := range levelRows[2] {
		if row.ParentID == nil {
			return nil, missingGroupParentError(row)
		}
		parent, ok := firstByID[*row.ParentID]
		if !ok {
			return nil, missingGroupParentError(row)
		}
		node := &GroupNode2{Group: *row, Children: make([]*GroupNode3, 0)}
		parent.Children = append(parent.Children, node)
		secondByID[row.ID] = node
	}
	for _, row := range levelRows[3] {
		if row.ParentID == nil {
			return nil, missingGroupParentError(row)
		}
		parent, ok := secondByID[*row.ParentID]
		if !ok {
			return nil, missingGroupParentError(row)
		}
		// 三级节点没有 Children 字段：再挂一层就是数据错误，组装阶段无从表达。
		parent.Children = append(parent.Children, &GroupNode3{Group: *row})
	}

	return tree, nil
}

// newGroupIndex 完成逐行校验并建立索引，同时返回已发现的问题。
//
// 非法行与重复主键都记入 problems 且**不进索引**：把坏行当成可用分组会让
// 父引用解析出一个层级/名称都不对的对象，错误被推迟到渲染阶段才暴露。
func newGroupIndex(rows []ProductGroup) (*groupIndex, []GroupProblem) {
	idx := &groupIndex{
		rows:       make(map[GroupRef]*ProductGroup, len(rows)),
		levelsByID: make(map[uint64][]uint8, len(rows)),
		refs:       make([]GroupRef, 0, len(rows)),
	}
	problems := make([]GroupProblem, 0)
	for i := range rows {
		row := &rows[i]
		ref := GroupRef{Level: row.Level, ID: row.ID}
		if err := row.Validate(); err != nil {
			problems = append(problems, GroupProblem{
				Kind:   GroupProblemInvalid,
				Group:  ref,
				Detail: err.Error(),
			})
			continue
		}
		if _, dup := idx.rows[ref]; dup {
			problems = append(problems, GroupProblem{
				Kind:   GroupProblemDuplicateID,
				Group:  ref,
				Detail: "同层级出现重复主键，父引用无法判定指向哪一行",
			})
			continue
		}
		idx.rows[ref] = row
		idx.refs = append(idx.refs, ref)
		idx.levelsByID[ref.ID] = append(idx.levelsByID[ref.ID], ref.Level)
	}
	// 排序让后续所有遍历（错误文案、环的代表节点）都与输入顺序无关。
	slices.SortFunc(idx.refs, compareGroupRef)
	for id := range idx.levelsByID {
		slices.Sort(idx.levelsByID[id])
	}
	return idx, problems
}

// resolveParent 在索引里解析父指针。
//
// 优先取 (Level-1, id)：这是三张源表原始语义下的唯一正确归属。若该处没有，
// 再按层级升序取同号的第一行，交给调用方判定为「越级挂载」——这样既不会把
// 「跨表同号」误判成越级（正常数据里上一级几乎总能命中），也能在 Level 被
// 标错时给出可定位的结果。
func (g *groupIndex) resolveParent(ref GroupRef, parentID uint64) (GroupRef, bool) {
	preferred := GroupRef{Level: ref.Level - 1, ID: parentID}
	if _, ok := g.rows[preferred]; ok {
		return preferred, true
	}
	// levelsByID 已按层级升序，取最小层级的那一行，保证同一份数据解析结果一致。
	if levels := g.levelsByID[parentID]; len(levels) > 0 {
		return GroupRef{Level: levels[0], ID: parentID}, true
	}
	return GroupRef{}, false
}

// compareGroupRef 按 (层级, ID) 排序，用于让索引与错误文案顺序稳定。
func compareGroupRef(a, b GroupRef) int {
	if c := cmp.Compare(a.Level, b.Level); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

// compareGroupRows 按 (sort_order, id) 排序。
//
// 再以 ID 兜底：sort_order 允许重复（运营常把一批分组设成同一个值），
// 没有兜底键时同一批分组的相对顺序取决于库的返回顺序，前端两次刷新就会
// 看到顺序变化。
func compareGroupRows(a, b *ProductGroup) int {
	if c := cmp.Compare(a.SortOrder, b.SortOrder); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

// compareGroupProblems 让问题清单顺序稳定（层级 → ID → 分类）。
func compareGroupProblems(a, b GroupProblem) int {
	if c := cmp.Compare(a.Group.Level, b.Group.Level); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Group.ID, b.Group.ID); c != 0 {
		return c
	}
	return cmp.Compare(string(a.Kind), string(b.Kind))
}

// formatGroupChain 把环上的节点按父指针顺序拼成 "a → b → a"。
func formatGroupChain(cycle []GroupRef) string {
	parts := make([]string, 0, len(cycle)+1)
	for _, ref := range cycle {
		parts = append(parts, ref.String())
	}
	if len(cycle) > 0 {
		parts = append(parts, cycle[0].String())
	}
	return strings.Join(parts, " → ")
}

// formatLevels 把层级集合拼成 "1/2" 形式，供越级错误文案说明父 id 实际
// 出现在哪些层级。
func formatLevels(levels []uint8) string {
	parts := make([]string, 0, len(levels))
	for _, level := range levels {
		parts = append(parts, strconv.Itoa(int(level)))
	}
	return strings.Join(parts, "/")
}

// missingGroupParentError 是装配阶段的最后防线。
//
// 结构校验已保证父节点存在，走到这里说明校验与装配的口径漂移（实现缺陷）。
// 宁可报内部错误也不能 panic：一个请求的 500 可以定位，进程崩溃会把整批
// 在线请求一起带走。
func missingGroupParentError(row *ProductGroup) error {
	return errs.Newf(errs.CodePLTInternal,
		"商品分组装配失败：%s 的父分组在校验通过后仍不可达（实现缺陷）",
		GroupRef{Level: row.Level, ID: row.ID})
}

// groupVisited 是边集遍历「已处理完」的节点状态。
//
// 未访问状态用 map 的零值 0 表达，不再单独声明一个永不使用的常量。
const groupVisited uint8 = 1

// findGroupCycles 在「子 → 父」边集上找出全部环，每个环返回一条代表链
// （链上相邻元素互为父子；环的闭合关系由 formatGroupChain 补首节点表达）。
//
// 实现要点：
//   - 迭代而非递归：深度只受节点数限制，绝不爆栈；
//   - 每个节点处理完即标记，因此一个环只报一次、总计 O(节点数)；
//   - refs 由调用方按 (层级, ID) 排好序，保证同一份数据每次报出的环一致。
func findGroupCycles(edges map[GroupRef]GroupRef, refs []GroupRef) [][]GroupRef {
	if len(edges) == 0 {
		return nil
	}
	state := make(map[GroupRef]uint8, len(edges))
	cycles := make([][]GroupRef, 0)
	for _, start := range refs {
		if state[start] == groupVisited {
			continue
		}
		// path + pos 记录本次走到的链路及每个节点在链上的位置：
		// 重复遇到链上节点即说明闭合，从该位置切出环。
		path := make([]GroupRef, 0, 4)
		pos := make(map[GroupRef]int, 4)
		cur := start
		for {
			if state[cur] == groupVisited {
				break
			}
			if i, seen := pos[cur]; seen {
				cycles = append(cycles, slices.Clone(path[i:]))
				break
			}
			pos[cur] = len(path)
			path = append(path, cur)
			next, ok := edges[cur]
			if !ok {
				break
			}
			cur = next
		}
		for _, ref := range path {
			state[ref] = groupVisited
		}
	}
	return cycles
}
