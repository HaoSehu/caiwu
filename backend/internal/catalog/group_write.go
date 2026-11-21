package catalog

// 商品分组写路径（管理端新建 / 修改 / 删除）。
//
// # 对应端点
//
//	POST   /api/v1/admin/product_groups        → adminCreateProductGroup
//	PATCH  /api/v1/admin/product_groups/{id}   → adminUpdateProductGroup
//	DELETE /api/v1/admin/product_groups/{id}   → adminDeleteProductGroup
//
// # 为什么单独一个文件与 handler
//
// 与 `admin_extra.go` / `admin_write.go` 同一先例：`http.go` 的 `Deps` 不扩字段，
// 写端点由独立的 `AdminGroupWriteHandler` 承载，装配层用 `MountAdminGroupWrite`
// 挂到同一棵 chi 路由树上。后续批次可并入 `Handler`，届时只搬方法、不改行为。
//
// # 契约缺口：`level` 无处可传（显式记录，不静默猜）
//
// 三张分组表（`catalog_first/second/third_product_groups`）各自 AUTO_INCREMENT，
// 同一个数字 ID 完全可能在一级与二级同时存在。而契约里：
//
//   - `ProductGroupInput` 只有 name / parent_id / sort / enabled，**没有 level**；
//   - `PATCH` / `DELETE` 只寻址 `{id}`，也没有 level。
//
// 于是「id=1 是一级分组还是二级分组」在请求里无从表达。旧实现（Laravel
// `StoreProductGroupRequest` / `UpdateProductGroupRequest`）把
// `effective_product_group_level` 作为**必填字段**，正是为了消歧。
//
// 本实现的裁决（三条，均不猜）：
//
//  1. **显式优先**：接受可选的 `?level=1|2|3` 查询参数（POST 上表示「新节点
//     的层级」，PATCH/DELETE 上表示「目标节点的层级」）。该参数 spec 未声明，
//     属**附加能力**：不带它时行为与不带参数的旧调用一致，带上即可消歧。
//  2. **唯一命中才自动推断**：不带 level 时，跨三张表解析 ID——
//     命中 1 处 → 就用它；命中 0 处 → 404；命中多处 → **422 并要求传 level**，
//     绝不按「最浅层 / 最深层」猜一个（猜错要么把分组建到错误层级，要么删错分组）。
//  3. POST 的层级由 `parent_id` 推断：无父 → 一级；父在一级 → 二级；
//     父在二级 → 三级；父在三级 → 422（没有第四级）。
//
// 这三条把「歧义」变成一次显式报错而不是一次静默的错误写入。协调者需在
// spec 的 `ProductGroupInput` / 路径参数上补 `level`（见 coordinatorTodo）。
//
// # 其它显式漂移
//
//   - `slug` / `code` / `product_type` / `icon` / `banner_image` / `description`
//     均**不在** `ProductGroupInput` 内，写路径不碰这些列（新建时不生成 slug）。
//     管理端读路径会把库里已有的 slug 原样输出，因此旧数据仍可见。
//   - `name` 长度按契约的 64 校验，而列宽是 100：契约更严，按契约走。
//   - 删除前置：旧实现会**物理删除**分组下的软删商品；本实现不做破坏性清理，
//     只要有商品（含已软删）就返回 409，由运营先迁移或彻底删除。少做一步
//     破坏性动作，比默默删掉历史订单引用着的商品安全。

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 分组写路径的哨兵错误。
//
// 用哨兵而不是直接返回业务码：适配器（`cmd/adapter`）只依赖本包的模型与
// 哨兵即可表达跨行前置失败，不 import `platform/errs`；域服务再把它们翻译成
// 带字段名的业务错误。与 `product_write.go` 的 `ErrProductGroupNotFound`
// 同一套做法。
var (
	// ErrGroupNotFound 表示目标分组在指定层级不存在。
	ErrGroupNotFound = errors.New("catalog: 商品分组不存在")
	// ErrGroupHasChildren 表示分组仍有下级分组，删除会撞外键 RESTRICT。
	ErrGroupHasChildren = errors.New("catalog: 商品分组仍有下级分组")
	// ErrGroupHasProducts 表示分组下仍有商品（含已软删），删除会撞外键 RESTRICT。
	ErrGroupHasProducts = errors.New("catalog: 商品分组下仍有商品")
	// ErrGroupSystem 表示系统内建分组不可删除（`is_system=1`）。
	ErrGroupSystem = errors.New("catalog: 系统内置分组不可删除")
	// ErrGroupSlugConflict 表示换父时撞上了 `uk_first_slug` / `uk_second_slug`：
	// 目标父分组下已有同 slug 的分组。
	//
	// 这是**正常的业务冲突**（409），不是数据损坏：写路径本身不写 slug，
	// 但换父会改变唯一键的前缀列，让原本唯一的组合变得重复。
	// 对运维的动作是「改个 slug 或换个父」，不是「去查脏数据」。
	ErrGroupSlugConflict = errors.New("catalog: 目标父分组下已存在同 slug 的分组")
	// ErrGroupLevelInvalid 表示显式 level 与 parent_id 的组合自相矛盾。
	ErrGroupLevelInvalid = errors.New("catalog: 分组层级与父分组不匹配")
)

// maxGroupNameLen 是分组名长度上限（契约 `ProductGroupInput.name.maxLength`）。
//
// 列宽是 100，但契约写 64：按**更严**的一侧校验，避免「接口通过、库截断/报 1406」。
const maxGroupNameLen = 64

// maxGroupSortOrder 是排序值上限（沿用旧实现 `sort_order` 校验的 min 0 / max 999999）。
const maxGroupSortOrder = 999_999

// GroupCreateInput 是新建分组的输入。
//
// `Level` 为 0 表示「按 parent_id 推断」；非 0 表示调用方显式指定（`?level=`），
// 此时必须与 parent_id 自洽（见 resolveCreateLevel）。
type GroupCreateInput struct {
	Name string
	// ParentID 为 nil 表示一级分组
	ParentID *uint64
	// Level 是显式层级（0 = 推断）
	Level uint8
	// SortOrder 是展示排序（>= 0）
	SortOrder int32
	// Enabled 为 nil 表示用列默认值（可见，对应 is_visible=1）
	Enabled *bool
}

// GroupUpdateInput 是修改分组的输入（部分更新）。
//
// 指针语义与 `productWriteRequest` 一致：nil = 「不改动」。注意 `ParentID`
// **不支持置空**：把二级/三级分组移到根是跨层移动（要换表），不在本端点范围内。
type GroupUpdateInput struct {
	Name      *string
	ParentID  *uint64
	SortOrder *int32
	Enabled   *bool
}

// GroupWriter 是分组写路径的持久化契约。
//
// 语义要求（写进接口而不是留给调用方记住）：
//   - `ResolveGroupCandidates` 返回该 ID 在三张表中**全部**命中的 (level, id)，按 level 升序；
//   - `CreateGroup` 插入并回读完整行；父分组并发被删时（外键 1452）返回 ErrGroupNotFound；
//   - `UpdateGroup` 行不存在返回 ErrGroupNotFound；
//   - `DeleteGroup` 行不存在返回 ErrGroupNotFound；仍被下级分组或商品引用返回
//     ErrGroupHasChildren / ErrGroupHasProducts；系统分组返回 ErrGroupSystem；
//   - 其余失败原样返回 error（带内部原因），由 HTTP 层归一成 500。
//
// 每个方法都是**一个事务**（事务边界由适配器持有，域内不接触 `database/sql`）。
type GroupWriter interface {
	ResolveGroupCandidates(ctx context.Context, id uint64) ([]GroupRef, error)
	CreateGroup(ctx context.Context, in GroupCreateInput) (*ProductGroup, error)
	UpdateGroup(ctx context.Context, ref GroupRef, in GroupUpdateInput) (*ProductGroup, error)
	DeleteGroup(ctx context.Context, ref GroupRef) error
}

// GroupWriteService 是分组写路径的用例层。
type GroupWriteService struct {
	repo GroupWriter
}

// NewGroupWriteService 构造服务；repo 为 nil 直接拒绝（fail-closed）。
func NewGroupWriteService(repo GroupWriter) (*GroupWriteService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: GroupWriter 不能为 nil（服务装配缺失）")
	}
	return &GroupWriteService{repo: repo}, nil
}

// Create 新建分组。
//
// 层级解析放在服务层而不是适配器：它决定「写哪张表」与「父指针往哪指」，
// 属于领域判断；适配器只按给定的 Level 落库。
func (s *GroupWriteService) Create(ctx context.Context, in GroupCreateInput) (*ProductGroup, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: GroupWriteService 未初始化（必须用 NewGroupWriteService 构造）")
	}
	normalized, err := normalizeGroupCreateInput(in)
	if err != nil {
		return nil, err
	}
	level, err := s.resolveCreateLevel(ctx, normalized)
	if err != nil {
		return nil, err
	}
	normalized.Level = level
	g, err := s.repo.CreateGroup(ctx, normalized)
	if err != nil {
		return nil, classifyGroupWriteError(err)
	}
	if g == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 新建分组后未返回分组行（适配器实现缺陷）")
	}
	return g, nil
}

// Update 修改分组（部分更新）。
func (s *GroupWriteService) Update(ctx context.Context, id uint64, in GroupUpdateInput, explicitLevel uint8) (*ProductGroup, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: GroupWriteService 未初始化（必须用 NewGroupWriteService 构造）")
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "分组 ID 不能为 0").
			WithFields(errs.FieldError{Field: pathParamID, Message: "必须是正整数"})
	}
	ref, err := s.resolveTargetRef(ctx, id, explicitLevel)
	if err != nil {
		return nil, err
	}
	normalized, err := normalizeGroupUpdateInput(in)
	if err != nil {
		return nil, err
	}
	// 换父只允许「同层换父」：新父必须位于 ref.Level-1，否则层级会变（要换表）。
	if normalized.ParentID != nil {
		if err := s.assertReparentWithinLevel(ctx, ref, *normalized.ParentID); err != nil {
			return nil, err
		}
	}
	g, err := s.repo.UpdateGroup(ctx, ref, normalized)
	if err != nil {
		return nil, classifyGroupWriteError(err)
	}
	if g == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 修改分组后未返回分组行（适配器实现缺陷）")
	}
	return g, nil
}

// Delete 删除分组。
func (s *GroupWriteService) Delete(ctx context.Context, id uint64, explicitLevel uint8) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"catalog: GroupWriteService 未初始化（必须用 NewGroupWriteService 构造）")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "分组 ID 不能为 0").
			WithFields(errs.FieldError{Field: pathParamID, Message: "必须是正整数"})
	}
	ref, err := s.resolveTargetRef(ctx, id, explicitLevel)
	if err != nil {
		return err
	}
	if err := s.repo.DeleteGroup(ctx, ref); err != nil {
		return classifyGroupWriteError(err)
	}
	return nil
}

// resolveCreateLevel 决定新分组写进哪一层。
//
// 显式 level 时只校验自洽（不与 parent 矛盾的唯一解释）；未显式时按父分组推断，
// 父 ID 跨层歧义一律 422 而不是猜。
func (s *GroupWriteService) resolveCreateLevel(ctx context.Context, in GroupCreateInput) (uint8, error) {
	if in.Level != 0 {
		if !validGroupLevel(in.Level) {
			return 0, levelFieldError(in.Level)
		}
		if err := s.assertParentForExplicitLevel(ctx, in.ParentID, in.Level); err != nil {
			return 0, err
		}
		return in.Level, nil
	}
	if in.ParentID == nil {
		return 1, nil
	}
	candidates, err := s.repo.ResolveGroupCandidates(ctx, *in.ParentID)
	if err != nil {
		return 0, errs.Newf(errs.CodePLTInternal, "解析父分组失败（内部错误，已记录原因）").
			WithCause(err)
	}
	// 只有一、二级能当父：三级是叶子层，没有第四级。
	usable := make([]GroupRef, 0, len(candidates))
	for _, c := range candidates {
		if c.Level == 1 || c.Level == 2 {
			usable = append(usable, c)
		}
	}
	switch len(usable) {
	case 0:
		return 0, parentFieldError(*in.ParentID, "父分组不存在（或位于不可挂载的第三级）")
	case 1:
		return usable[0].Level + 1, nil
	default:
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"parent_id=%d 在一级与二级分组中同时存在，无法判定新分组的层级；请显式传 ?level=2 或 level=3",
			*in.ParentID).
			WithFields(errs.FieldError{Field: "parent_id", Message: "跨层歧义，请显式传 level"})
	}
}

// assertParentForExplicitLevel 校验「显式 level + parent_id」的组合自洽。
func (s *GroupWriteService) assertParentForExplicitLevel(ctx context.Context, parentID *uint64, level uint8) error {
	if level == 1 {
		if parentID != nil {
			return errs.New(errs.CodePLTValidationFailed,
				"一级分组不能有父分组（parent_id 必须为空）").
				WithFields(errs.FieldError{Field: "parent_id", Message: "一级分组不能有父分组"})
		}
		return nil
	}
	if parentID == nil {
		return errs.Newf(errs.CodePLTValidationFailed, "%d 级分组必须有父分组", level).
			WithFields(errs.FieldError{Field: "parent_id", Message: "该层级必须提供父分组"})
	}
	return s.assertParentAtLevel(ctx, *parentID, level-1)
}

// assertParentAtLevel 校验 parentID 确实位于 wantLevel 级。
//
// 新建（显式 level）与换父共用同一判定：两者要回答的是同一个问题——
// 「这个 ID 能不能当第 wantLevel 级的父」。各写一份必然漂移（一处改了
// 层级关系而另一处没改），因此只有这一个实现。
func (s *GroupWriteService) assertParentAtLevel(ctx context.Context, parentID uint64, wantLevel uint8) error {
	candidates, err := s.repo.ResolveGroupCandidates(ctx, parentID)
	if err != nil {
		return errs.Newf(errs.CodePLTInternal, "解析父分组失败（内部错误，已记录原因）").WithCause(err)
	}
	for _, c := range candidates {
		if c.Level == wantLevel {
			return nil
		}
	}
	return parentFieldError(parentID, "该 ID 不在 "+levelNumberLabel(wantLevel)+" 级分组中")
}

// resolveTargetRef 解析 PATCH / DELETE 的目标分组。
//
// 显式 level 时只要求该层存在；否则跨三张表解析，唯一命中才放行，
// 多处命中 422 并提示传 level——删除与修改都不允许猜。
func (s *GroupWriteService) resolveTargetRef(ctx context.Context, id uint64, explicitLevel uint8) (GroupRef, error) {
	if explicitLevel != 0 {
		if !validGroupLevel(explicitLevel) {
			return GroupRef{}, levelFieldError(explicitLevel)
		}
		// 是否存在由适配器在操作时判定（同一事务内），这里只构造引用。
		return GroupRef{Level: explicitLevel, ID: id}, nil
	}
	candidates, err := s.repo.ResolveGroupCandidates(ctx, id)
	if err != nil {
		return GroupRef{}, errs.Newf(errs.CodePLTInternal, "解析商品分组失败（内部错误，已记录原因）").
			WithCause(err)
	}
	switch len(candidates) {
	case 0:
		return GroupRef{}, errs.New(errs.CodePLTNotFound, "商品分组不存在")
	case 1:
		return candidates[0], nil
	default:
		return GroupRef{}, errs.Newf(errs.CodePLTValidationFailed,
			"分组 ID %d 在一级/二级/三级分组中同时存在，无法判定目标；请显式传 ?level=1|2|3", id).
			WithFields(errs.FieldError{Field: "level", Message: "跨层歧义，请显式传 level"})
	}
}

// assertReparentWithinLevel 校验新父分组与目标处于同一棵子树且层级恰好低一级。
func (s *GroupWriteService) assertReparentWithinLevel(ctx context.Context, ref GroupRef, parentID uint64) error {
	if ref.Level == 1 {
		return errs.New(errs.CodePLTValidationFailed,
			"一级分组不能有父分组（不能把它挂到别的分组下）").
			WithFields(errs.FieldError{Field: "parent_id", Message: "一级分组不能有父分组"})
	}
	return s.assertParentAtLevel(ctx, parentID, ref.Level-1)
}

// normalizeGroupCreateInput 归一化并校验新建输入。
func normalizeGroupCreateInput(in GroupCreateInput) (GroupCreateInput, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "分组名称不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if utf8.RuneCountInString(in.Name) > maxGroupNameLen {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"分组名称过长：%d 字符（上限 %d）", utf8.RuneCountInString(in.Name), maxGroupNameLen).
			WithFields(errs.FieldError{Field: "name", Message: "不能超过 64 个字符"})
	}
	if in.SortOrder < 0 || in.SortOrder > maxGroupSortOrder {
		return in, sortFieldError(in.SortOrder)
	}
	return in, nil
}

// normalizeGroupUpdateInput 归一化并校验修改输入（全部字段可选）。
func normalizeGroupUpdateInput(in GroupUpdateInput) (GroupUpdateInput, error) {
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return in, errs.New(errs.CodePLTValidationFailed, "分组名称不能为空").
				WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
		}
		if utf8.RuneCountInString(name) > maxGroupNameLen {
			return in, errs.Newf(errs.CodePLTValidationFailed,
				"分组名称过长：%d 字符（上限 %d）", utf8.RuneCountInString(name), maxGroupNameLen).
				WithFields(errs.FieldError{Field: "name", Message: "不能超过 64 个字符"})
		}
		in.Name = &name
	}
	if in.SortOrder != nil && (*in.SortOrder < 0 || *in.SortOrder > maxGroupSortOrder) {
		return in, sortFieldError(*in.SortOrder)
	}
	if in.ParentID != nil && *in.ParentID == 0 {
		return in, parentFieldError(0, "必须是正整数")
	}
	return in, nil
}

// classifyGroupWriteError 把哨兵错误翻译成对外业务码。
//
// # 关于 404 与 409 的码表缺口
//
// `platform/errs` 没有 `CAT_GROUP_NOT_FOUND` / `CAT_GROUP_IN_USE`：
//
//   - 404 复用 `PLT_NOT_FOUND`（语义完全一致，且是登记过的通用码）；
//   - 409 复用 `IDN_CONFLICT`——它的标题正是「当前状态不允许该操作」，与
//     「分组下还有子分组/商品，先去处理」完全吻合。借用其它域的 409
//     （如 `CAT_PRODUCT_OFF_SALE`）会让客户端按 code 分支时误判成「商品下架」，
//     比前缀不匹配危险得多。
//
// 新增 `CAT_GROUP_IN_USE(409)` 需改 `platform/errs`（共享文件，不在本批边界内），
// 已登记进 coordinatorTodo；登记后把下面两处替换即可，行为不变。
func classifyGroupWriteError(err error) error {
	switch {
	case errors.Is(err, ErrGroupNotFound):
		return errs.New(errs.CodePLTNotFound, "商品分组不存在")
	case errors.Is(err, ErrGroupSystem):
		return errs.New(errs.CodeIDNConflict,
			"系统内置分组不允许删除（is_system=1）；如确需下线，请把 enabled 置为 false")
	case errors.Is(err, ErrGroupHasChildren):
		return errs.New(errs.CodeIDNConflict, "该分组下仍有下级分组，请先删除下级分组后再删除")
	case errors.Is(err, ErrGroupHasProducts):
		return errs.New(errs.CodeIDNConflict,
			"该分组下仍有商品（含已软删），请先迁移或彻底删除这些商品后再删除分组")
	case errors.Is(err, ErrGroupSlugConflict):
		return errs.New(errs.CodeIDNConflict,
			"目标父分组下已存在相同 slug 的分组，无法移入；请改用其它父分组")
	case errors.Is(err, ErrGroupLevelInvalid):
		return errs.New(errs.CodePLTValidationFailed, "分组层级与父分组不匹配")
	default:
		// 未识别的错误归一成内部错误（500）：连接断开 / 死锁 / 磁盘满不该被
		// 翻成 4xx，否则客户端会以为参数错而无脑重试，监控也看不到 5xx。
		return errs.Newf(errs.CodePLTInternal, "商品分组写路径失败（内部错误，已记录原因）").
			WithCause(err)
	}
}

// validGroupLevel 报告层级是否落在 1..3。
func validGroupLevel(level uint8) bool { return level >= 1 && level <= 3 }

// levelFieldError 构造 level 参数的字段级 422。
func levelFieldError(level uint8) error {
	return errs.Newf(errs.CodePLTValidationFailed, "level 非法：%d（只允许 1/2/3）", level).
		WithFields(errs.FieldError{Field: "level", Message: "只允许 1/2/3"})
}

// parentFieldError 构造 parent_id 的字段级 422。
func parentFieldError(parentID uint64, why string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "parent_id=%d 不可用：%s", parentID, why).
		WithFields(errs.FieldError{Field: "parent_id", Message: why})
}

// sortFieldError 构造 sort 的字段级 422。
func sortFieldError(v int32) error {
	return errs.Newf(errs.CodePLTValidationFailed,
		"sort 非法：%d（允许 0..%d）", v, maxGroupSortOrder).
		WithFields(errs.FieldError{Field: "sort", Message: "必须是 0..999999 的整数"})
}

// levelNumberLabel 返回「第 N 级」的中文写法，供错误文案使用。
func levelNumberLabel(level uint8) string {
	switch level {
	case 1:
		return "一"
	case 2:
		return "二"
	case 3:
		return "三"
	default:
		return "未知"
	}
}
