package content

// 分类服务：读取 + 树组装（含环检测）。
//
// # 为什么必须做环检测
//
// `content_categories.parent_id` 是裸 BIGINT 自引用（列上线后），没有
// 「父节点不能是后代」这类数据库约束。历史数据完全可能因为误操作留下
// 「父指针自指」「父子互指成环」的脏行。任何递归组装遇到环都会一路下钻
// 直到栈耗尽，而崩溃点离真正的坏行很远，排障成本极高。
//
// 因此本文件的原则与 catalog/group.go 一致：
//  1. 先做**全量**结构校验（行非法 / 主键重复 / 孤儿 / 自指 / 成环），
//     有问题就一次性列出并拒绝组装——不静默丢弃坏节点，也不「修一轮、
//     跑一轮、再发现下一处」；
//  2. 环检测走显式边集而非递归，遍历深度由数据量封顶，坏数据只会报错
//     不会爆栈；
//  3. 校验与组装都是纯函数：不读库、不取时钟，单测不需要数据库。
//
// # 与 catalog 分组树的差异
//
// 分类树是**任意深度**（分类只有一层自引用，不像商品严格三级），
// 所以节点用统一的「Children 切片」而不是三层具体类型。父子约束只剩
// 一条：父与子必须属于**同一内容类型**——notice 分类挂在 help 分类下，
// 两个站点的分类导航都会错位。

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// maxReportedCategoryProblems 是错误文案里最多列出的问题条数。
//
// 只截断**文案**，不截断 CategoryTreeError.Problems：脏行多时把节点
// 清单全塞进错误串既撑爆响应体又没人看得完，但调用方仍需要完整清单
// 来做修复工单，所以数据留全、文案限量。
const maxReportedCategoryProblems = 20

// CategoryProblemKind 是分类树结构问题的分类。
//
// 分类而不是只给一句「结构非法」：不同分类的修复动作完全不同——
// 孤儿要改父指针或补建父分类，重复主键要合并/改号，环要先断开一条边。
type CategoryProblemKind string

const (
	// CategoryProblemInvalid 分类行自身不合法（主键为 0、类型非法、
	// 名称为空、slug 不安全等，由 Category.Validate 判定）
	CategoryProblemInvalid CategoryProblemKind = "invalid"
	// CategoryProblemDuplicateID 出现重复主键，父引用无法判定指向哪一行
	CategoryProblemDuplicateID CategoryProblemKind = "duplicate_id"
	// CategoryProblemOrphan 父分类 ID 不存在
	CategoryProblemOrphan CategoryProblemKind = "orphan"
	// CategoryProblemSelfParent 父指针解析后指向分类自身
	CategoryProblemSelfParent CategoryProblemKind = "self_parent"
	// CategoryProblemCycle 父子指针首尾相连成环
	CategoryProblemCycle CategoryProblemKind = "cycle"
	// CategoryProblemTypeMismatch 父子分属不同内容类型
	CategoryProblemTypeMismatch CategoryProblemKind = "type_mismatch"
)

// categoryProblemLabels 是问题分类的中文文案。
//
// 用映射而不是 switch：新增分类时漏写标签只会退化成英文码，
// 不会让编译期检查挡住整批构建。
var categoryProblemLabels = map[CategoryProblemKind]string{
	CategoryProblemInvalid:      "分类行自身非法",
	CategoryProblemDuplicateID:  "主键重复",
	CategoryProblemOrphan:       "父分类不存在（孤儿节点）",
	CategoryProblemSelfParent:   "父指针指向自身",
	CategoryProblemCycle:        "父子指针成环",
	CategoryProblemTypeMismatch: "父子内容类型不一致",
}

// CategoryProblem 描述一个具体的结构问题，供运维按节点逐条修复。
type CategoryProblem struct {
	Kind CategoryProblemKind
	// CategoryID 是出问题的分类
	CategoryID uint64
	// ParentID 是相关的父引用（孤儿/自指/类型不一致时非 nil；成环时为 nil，
	// 环在 Detail 里）
	ParentID *uint64
	// Detail 是面向运维的补充说明（中文，可指出环的完整链路）
	Detail string
}

// String 拼出单条问题的一行文案。
func (p CategoryProblem) String() string {
	label, ok := categoryProblemLabels[p.Kind]
	if !ok {
		label = string(p.Kind)
	}
	text := label + "：分类 id=" + itoaU64(p.CategoryID)
	if p.ParentID != nil {
		text += "（父分类 id=" + itoaU64(*p.ParentID) + "）"
	}
	if p.Detail != "" {
		text += "；" + p.Detail
	}
	return text
}

// CategoryTreeError 汇总一次组装中发现的全部结构问题。
//
// 它通过 Unwrap 暴露业务错误码，HTTP 层用 errs.From 即可渲染 problem+json。
// 错误码用 CNT_ARTICLE_NOT_FOUND 是不对的（那是 404），这里用
// PLT_VALIDATION_FAILED（422）：问题出在**数据配置**而非服务端 bug，
// 且 422 的 detail 不会被清洗，逐节点清单才能传到运营手上。
type CategoryTreeError struct {
	// Problems 是全部问题（未截断），调用方可逐条展示或落成修复工单
	Problems []CategoryProblem
	// business 只构造一次，保证 Unwrap 稳定
	business *errs.Error
}

// newCategoryTreeError 汇总问题并生成对外文案。
func newCategoryTreeError(problems []CategoryProblem) *CategoryTreeError {
	listed := problems
	if len(listed) > maxReportedCategoryProblems {
		listed = listed[:maxReportedCategoryProblems]
	}
	parts := make([]string, 0, len(listed))
	for i := range listed {
		parts = append(parts, listed[i].String())
	}
	detail := fmt.Sprintf("文章分类结构异常，共 %d 处，无法组装分类树：", len(problems)) +
		strings.Join(parts, "；")
	if rest := len(problems) - len(listed); rest > 0 {
		detail += fmt.Sprintf("；另有 %d 处问题未列出", rest)
	}
	return &CategoryTreeError{
		Problems: slices.Clone(problems),
		business: errs.New(errs.CodePLTValidationFailed, detail),
	}
}

// Error 返回业务错误文案；nil 接收者不 panic（便于日志链与 defer 场景）。
func (e *CategoryTreeError) Error() string {
	if e == nil || e.business == nil {
		return "content: 文章分类结构异常"
	}
	return e.business.Error()
}

// Unwrap 暴露业务错误，使 errors.As / errs.As 能取到错误码。
func (e *CategoryTreeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.business
}

// CategoryRepository 是分类读取的持久化契约。
//
// 适配器必须实现的语义：
//   - `ListAll` 返回**全部**分类（含禁用），按 content_type 分组时由
//     组装器负责；返回顺序不限，组装时会按 (sort_order, id) 重排。
//   - `GetByID` 无行时返回 `ErrCategoryNotFound`，不要返回 `(nil, nil)`。
//
// 禁用分类也返回：管理端需要看到它们，而且已挂文章仍引用它的名字快照；
// 公众端是否展示由 CategoryStatus 决定，不由读取层过滤。
type CategoryRepository interface {
	// ListAll 返回全部分类行。
	ListAll(ctx context.Context) ([]Category, error)
	// GetByID 按主键读取分类；无行返回 ErrCategoryNotFound。
	GetByID(ctx context.Context, id uint64) (*Category, error)
}

// CategoryNode 是组装出的分类树节点（任意深度）。
type CategoryNode struct {
	Category Category
	// Children 一律非 nil：JSON 里 `[]` 与 `null` 是两种形状，
	// 后者会让前端的 `.map/.length` 直接崩掉。
	Children []*CategoryNode
}

// CategoryTree 是校验通过后组装出的分类树。
//
// 按内容类型分两棵根列表：notice 与 help 是两套独立的站点导航，
// 混在一棵树里会让「公告分类的根」出现在帮助页面的分类栏。
type CategoryTree struct {
	// Notice 是公告分类的根节点，已按 (sort_order, id) 升序
	Notice []*CategoryNode
	// Help 是帮助分类的根节点，已按 (sort_order, id) 升序
	Help []*CategoryNode
}

// Count 返回树中分类节点总数，供调用方做完整性自检。
func (t *CategoryTree) Count() int {
	if t == nil {
		return 0
	}
	n := 0
	var walk func(nodes []*CategoryNode)
	walk = func(nodes []*CategoryNode) {
		for _, node := range nodes {
			n++
			walk(node.Children)
		}
	}
	walk(t.Notice)
	walk(t.Help)
	return n
}

// CategoryService 是分类树用例层。
type CategoryService struct {
	repo CategoryRepository
}

// NewCategoryService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等第一次 BuildTree
// 才 panic。漏注入依赖属于装配错误，必须在启动阶段暴露。
func NewCategoryService(repo CategoryRepository) (*CategoryService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: CategoryRepository 不能为 nil（服务装配缺失）")
	}
	return &CategoryService{repo: repo}, nil
}

// BuildTree 读取全部分类并组装两棵分类树。
//
// 结构有任何问题（孤儿 / 自指 / 成环 / 重复主键 / 行非法 / 父子类型不符）
// 都返回 *CategoryTreeError 并携带全部问题节点；绝不「跳过坏节点继续组装」——
// 那样用户端会看到一棵凭空少了几个分类的导航，而且没人知道少了什么。
func (s *CategoryService) BuildTree(ctx context.Context) (*CategoryTree, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: CategoryService 未初始化（必须用 NewCategoryService 构造）")
	}
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("content: 读取文章分类失败: %w", err)
	}
	return buildCategoryTree(rows)
}

// ListEnabled 按内容类型列出启用状态的扁平分类（供筛选下拉）。
//
// 与 BuildTree 分开而不是「树里挑 enabled」：扁平列表不需要父子完整性，
// 一个孤儿的禁用分类不该让整个下拉报错。返回值按 (sort_order, id) 排序。
func (s *CategoryService) ListEnabled(ctx context.Context, contentType Type) ([]Category, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: CategoryService 未初始化（必须用 NewCategoryService 构造）")
	}
	if !contentType.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"内容类型非法：%q（只允许 notice/help）", string(contentType))
	}
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("content: 读取文章分类失败: %w", err)
	}
	out := make([]Category, 0, len(rows))
	for i := range rows {
		row := rows[i]
		if row.Type != contentType || row.Status != CategoryEnabled {
			continue
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b Category) int {
		return compareCategoryRows(&a, &b)
	})
	return out, nil
}

// buildCategoryTree 是纯函数版的组装逻辑：不读库、不取时钟。
//
// 阶段严格分开：先「逐行校验 + 建索引」，再「解析父指针并收集问题」，
// 最后「组装」。组装只在校验零问题时进行，因此装配路径里不需要处理
// 「父节点可能不存在」的分支——分支越多越容易漏掉某条静默丢弃。
func buildCategoryTree(rows []Category) (*CategoryTree, error) {
	index, problems := newCategoryIndex(rows)

	// ── 阶段 2：解析父指针，收集孤儿 / 自指 / 类型不符 / 环 ──
	// edges 是「子 → 父」的有向边集，覆盖所有能解析出来的父引用
	// （含类型不符的边）：环检测看的是指针关系本身，不先按类型过滤，
	// 否则被标错类型的环会退化成一堆「类型不符」而看不出真正危险的形状。
	edges := make(map[uint64]uint64, len(index.rows))
	for _, id := range index.ids {
		row := index.rows[id]
		if row.ParentID == nil {
			continue
		}
		parent, found := index.rows[*row.ParentID]
		switch {
		case !found:
			problems = append(problems, CategoryProblem{
				Kind:       CategoryProblemOrphan,
				CategoryID: id,
				ParentID:   row.ParentID,
				Detail:     "父分类 ID 不存在（父分类可能从未创建或已被物理删除）",
			})
			continue
		case *row.ParentID == id:
			problems = append(problems, CategoryProblem{
				Kind:       CategoryProblemSelfParent,
				CategoryID: id,
				ParentID:   row.ParentID,
				Detail:     "父指针指向自身，递归组装会无限下钻",
			})
			continue
		case parent.Type != row.Type:
			problems = append(problems, CategoryProblem{
				Kind:       CategoryProblemTypeMismatch,
				CategoryID: id,
				ParentID:   row.ParentID,
				Detail: fmt.Sprintf("分类属于 %s，而父分类属于 %s（公/帮助两套导航会互相串页）",
					string(row.Type), string(parent.Type)),
			})
		}
		edges[id] = *row.ParentID
	}

	// 环检测：即使在畸形数据上也能在 O(节点数) 内终止，不会爆栈。
	for _, cycle := range findCategoryCycles(edges, index.ids) {
		problems = append(problems, CategoryProblem{
			Kind:       CategoryProblemCycle,
			CategoryID: cycle[0],
			Detail:     "父子指针成环：" + formatCategoryChain(cycle),
		})
	}

	if len(problems) > 0 {
		// 排序只为让错误文案稳定：map 遍历顺序随机，同一份脏数据每次
		// 报出的次序不同会让运维误以为「又多了一处」。
		slices.SortStableFunc(problems, compareCategoryProblems)
		return nil, newCategoryTreeError(problems)
	}

	// ── 阶段 3：组装（此时结构已保证合法） ──
	// 两遍：先为所有分类建节点，再按 index.ids 的稳定顺序挂载。
	// 之所以不能「一边建节点一边挂」：sort_order 是**同级**排序键，
	// 子节点的 sort_order 完全可能小于父节点（如子=1、父=2），
	// 单遍历顺序会让父节点尚未建好就已经被引用。
	nodes := make(map[uint64]*CategoryNode, len(index.rows))
	for _, id := range index.ids {
		row := index.rows[id]
		nodes[id] = &CategoryNode{Category: *row, Children: make([]*CategoryNode, 0)}
	}
	tree := &CategoryTree{Notice: make([]*CategoryNode, 0), Help: make([]*CategoryNode, 0)}
	for _, id := range index.ids {
		row := index.rows[id]
		node := nodes[id]
		if row.ParentID == nil {
			if !appendCategoryRoot(tree, row.Type, node) {
				// Category.Validate 已拒绝非法类型，走到这里说明枚举与
				// 组装分支漂移（实现缺陷）：宁可报错也不能把根节点静默丢掉。
				return nil, errs.Newf(errs.CodePLTInternal,
					"分类 %d 的内容类型 %q 没有对应的根列表（实现缺陷）",
					id, string(row.Type))
			}
			continue
		}
		parent, ok := nodes[*row.ParentID]
		if !ok {
			// 结构校验已保证父节点存在；走到这里说明校验与装配的口径
			// 漂移（实现缺陷）。报内部错误而不是 panic。
			return nil, errs.Newf(errs.CodePLTInternal,
				"分类装配失败：分类 %d 的父分类 %d 在校验通过后仍不可达（实现缺陷）",
				id, *row.ParentID)
		}
		parent.Children = append(parent.Children, node)
	}
	return tree, nil
}

// appendCategoryRoot 把根节点放进对应内容类型的根列表。
//
// 出现未知类型时显式丢弃并返回 false 而不是默认塞进 notice：否则将来
// 新增内容类型会静默地把它的分类混进公告导航里。调用方用返回值判断
// 是否属于「实现缺陷」。
func appendCategoryRoot(tree *CategoryTree, contentType Type, node *CategoryNode) bool {
	switch contentType {
	case TypeNotice:
		tree.Notice = append(tree.Notice, node)
		return true
	case TypeHelp:
		tree.Help = append(tree.Help, node)
		return true
	default:
		return false
	}
}

// categoryIndex 是扁平列表的按 ID 索引。
type categoryIndex struct {
	rows map[uint64]*Category
	// ids 按 (content_type, sort_order, id) 排序，供稳定遍历与组装
	ids []uint64
}

// newCategoryIndex 完成逐行校验并建立索引，同时返回已发现的问题。
//
// 非法行与重复主键都记入 problems 且**不进索引**：把坏行当成可用分类
// 会让父引用解析出一个类型/名称都不对的对象，错误被推迟到渲染阶段才暴露。
func newCategoryIndex(rows []Category) (*categoryIndex, []CategoryProblem) {
	idx := &categoryIndex{
		rows: make(map[uint64]*Category, len(rows)),
		ids:  make([]uint64, 0, len(rows)),
	}
	problems := make([]CategoryProblem, 0)
	for i := range rows {
		row := &rows[i]
		if err := row.Validate(); err != nil {
			problems = append(problems, CategoryProblem{
				Kind:       CategoryProblemInvalid,
				CategoryID: row.ID,
				Detail:     err.Error(),
			})
			continue
		}
		if _, dup := idx.rows[row.ID]; dup {
			problems = append(problems, CategoryProblem{
				Kind:       CategoryProblemDuplicateID,
				CategoryID: row.ID,
				Detail:     "同一 ID 出现多行，父引用无法判定指向哪一行",
			})
			continue
		}
		idx.rows[row.ID] = row
		idx.ids = append(idx.ids, row.ID)
	}
	// 排序让后续所有遍历（错误文案、环的代表节点、组装顺序）都与输入顺序无关。
	slices.SortFunc(idx.ids, func(a, b uint64) int {
		return compareCategoryRows(idx.rows[a], idx.rows[b])
	})
	return idx, problems
}

// compareCategoryRows 按 (content_type, sort_order, id) 排序。
//
// 再以 ID 兜底：sort_order 允许重复（运营常把一批分类设成同一个值），
// 没有兜底键时同一批分类的相对顺序取决于库的返回顺序，前端两次刷新
// 就会看到顺序变化。
func compareCategoryRows(a, b *Category) int {
	if c := cmp.Compare(string(a.Type), string(b.Type)); c != 0 {
		return c
	}
	if c := cmp.Compare(a.SortOrder, b.SortOrder); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

// compareCategoryProblems 让问题清单顺序稳定（分类 ID → 问题种类）。
//
// 同一节点可能同时出现多条问题（如自指 + 类型不符），第二键保证顺序确定。
func compareCategoryProblems(a, b CategoryProblem) int {
	if c := cmp.Compare(a.CategoryID, b.CategoryID); c != 0 {
		return c
	}
	return cmp.Compare(string(a.Kind), string(b.Kind))
}

// formatCategoryChain 把环上的节点按父指针顺序拼成 "a → b → a"。
func formatCategoryChain(cycle []uint64) string {
	parts := make([]string, 0, len(cycle)+1)
	for _, id := range cycle {
		parts = append(parts, "id="+itoaU64(id))
	}
	if len(cycle) > 0 {
		parts = append(parts, "id="+itoaU64(cycle[0]))
	}
	return strings.Join(parts, " → ")
}

// categoryVisited 是边集遍历「已处理完」的节点状态。
//
// 未访问状态用 map 的零值 0 表达，不再单独声明一个永不使用的常量。
const categoryVisited uint8 = 1

// findCategoryCycles 在「子 → 父」边集上找出全部环，每个环返回一条代表链。
//
// 实现要点：
//   - 迭代而非递归：深度只受节点数限制，绝不爆栈；
//   - 每个节点处理完即标记，因此一个环只报一次、总计 O(节点数)；
//   - ids 由调用方排好序，保证同一份数据每次报出的环一致。
func findCategoryCycles(edges map[uint64]uint64, ids []uint64) [][]uint64 {
	if len(edges) == 0 {
		return nil
	}
	state := make(map[uint64]uint8, len(edges))
	cycles := make([][]uint64, 0)
	for _, start := range ids {
		if state[start] == categoryVisited {
			continue
		}
		// path + pos 记录本次走到的链路及每个节点在链上的位置：
		// 重复遇到链上节点即说明闭合，从该位置切出环。
		path := make([]uint64, 0, 4)
		pos := make(map[uint64]int, 4)
		cur := start
		for {
			if state[cur] == categoryVisited {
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
		for _, id := range path {
			state[id] = categoryVisited
		}
	}
	return cycles
}

// itoaU64 是无依赖的十进制转换。
//
// 用独立小函数而不是在每处 fmt.Sprintf：错误文案里出现十几次 ID，
// 集中一处便于将来换成 strconv.AppendUint（fmt 的格式化在热路径上更贵）。
func itoaU64(v uint64) string { return strconv.FormatUint(v, 10) }
