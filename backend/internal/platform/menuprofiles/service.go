package menuprofiles

// 本文件是「管理端按分群更新菜单模板」的用例层（1 个端点）。
//
// # 一个用例：Save
//
// 顺序（顺序本身是规则）：
//
//  1. 入参的**形状**校验（分群非空、菜单列表非空）——422；
//  2. 读当前行，取回已有 action_whitelist（无行则为 nil = 不额外限制）；
//  3. 以「新菜单键 + 原白名单」写回（原子 upsert，version 自增）。
//
// 第 2 步是本文件的全部价值所在：契约请求体没有 action_whitelist，若直接
// 复用「整份替换」的写入语义，一次只改菜单键的调用会把白名单清成 NULL，
// 等于**放宽**动作权限。菜单隐藏从来不等于授权，见 model.go 文件头。
//
// # 为什么形状校验在这里、语义校验在仓储
//
// 「分群是否在闭集内」「菜单键字符集 / 上限 / 重复」「动作键是否登记」
// 属于 serviceconsole 域的知识（它维护 `serviceconsole_customer_menu_profiles`
// 与动作键注册表）。本包**不复制**这些规则：适配器把 Save 桥接到
// `serviceconsole.MenuService.Save`，那里的 422 原样上抛。
//
// 本层只拦「任何实现都必须拒绝」的空值：空分群与空菜单。空菜单会让前端
// 侧栏整体消失，而空分群在 SQL 里只会得到一条永远匹配不到请求的行。

import (
	"context"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Repository 菜单模板读写（必填）。
	Repository Repository
}

// Service 是本域的用例集。
type Service struct {
	repo Repository
}

// NewService 构造用例集；Repository 为 nil 即拒绝（fail-closed）。
func NewService(deps ServiceDeps) (*Service, error) {
	if deps.Repository == nil {
		return nil, missingDep("Repository 不能为 nil（否则无法读写菜单模板）")
	}
	return &Service{repo: deps.Repository}, nil
}

// SaveInput 是一次保存的输入（来自 HTTP 层，已解析）。
type SaveInput struct {
	// CustomerType 来自请求体，**不是**路径参数（本端点没有路径参数）。
	CustomerType string
	// MenuKeys 是整份菜单（请求里没出现的键等于被删除）。
	MenuKeys []string
}

// Save 更新某分群的菜单模板，并保留既有动作白名单。
func (s *Service) Save(ctx context.Context, in SaveInput) (*Profile, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := validateShape(in); err != nil {
		return nil, err
	}

	existing, err := s.repo.Get(ctx, in.CustomerType)
	if err != nil {
		return nil, fmt.Errorf("menuprofiles: 读取客户类型 %q 的现有模板失败: %w",
			in.CustomerType, err)
	}
	// existing == nil 表示该分群**还没有**模板行：此时白名单留 nil，
	// 落库为 SQL NULL（「不额外限制」），与 serviceconsole 的首次保存一致。
	var whitelist []string
	if existing != nil {
		whitelist = cloneStrings(existing.ActionWhitelist)
	}

	saved, err := s.repo.Save(ctx, Write{
		CustomerType:    in.CustomerType,
		MenuKeys:        cloneStrings(in.MenuKeys),
		ActionWhitelist: whitelist,
	})
	if err != nil {
		// 仓储（桥接 serviceconsole）已把校验失败表达为 *errs.Error（422）；
		// 其余为内部错误。原样上抛，不重写文案——重写会让「第 3 项动作键
		// 未登记」这类可操作信息丢失。
		return nil, err
	}
	if saved == nil {
		// 适配器违约返回 (nil, nil)：没有回读行就无法回报版本号，
		// 前端缓存键会与库里的真实版本脱节。
		return nil, errs.New(errs.CodePLTInternal,
			"menuprofiles: 保存后适配器返回空行（实现缺陷）")
	}
	return saved, nil
}

// ready 报告服务是否已被正确构造。
//
// 零值 Service 不可能持有仓储，放行只会换来 nil 解引用 panic：
// 一个请求的 500 可以定位，进程崩溃会把整批在线请求一起带走。
func (s *Service) ready() error {
	if s == nil || s.repo == nil {
		return missingDep("Service 未初始化（必须用 NewService 构造）")
	}
	return nil
}

// validateShape 校验「任何实现都必须拒绝」的空值。
//
// 刻意不在这里校验字符集与闭集：那些是 serviceconsole 域的规则，
// 复制一份只会在两处漂移时产生「一个端点接受、另一个拒绝」的诡异差异。
func validateShape(in SaveInput) error {
	if in.CustomerType == "" {
		return fieldError("customer_type", "必须指定客户类型（personal / enterprise / channel）")
	}
	if len(in.MenuKeys) == 0 {
		// 空菜单会让侧栏整体消失，用户会以为「功能被下架」。
		return fieldError("menu_keys", "菜单键不能为空（整份替换语义：空数组等于清空菜单）")
	}
	return nil
}

// fieldError 构造 422 业务错误（带字段定位）。
func fieldError(field, detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail).
		WithFields(errs.FieldError{Field: field, Message: detail})
}
