package serviceconsole

// 客户菜单模板的用例层：管理端读写 + 客户端导航求值 + 动作白名单叠加。
//
// # 为什么读路径与写路径的严格程度不同
//
// 写路径（Save）属于管理端配置动作，输入错误必须立刻 422 并指出是第几项
// 哪个键：写进一个前端映射不到路由的菜单键、或一个未登记的动作键，等于给
// 运营一个「配了但永远不生效」的开关，而没人会去后台复核。
//
// 读路径（Resolve）服务于全站每一个已登录用户的侧栏。库里的 JSON 列在本
// 域诞生前就存在，历史写口未做校验；把历史上「结构合法但风格不佳」的配置
// （多余空格、重复键、已下线的动作键）判成 500，会让该分群的全体用户连
// 导航都拿不到。因此读路径只拒绝真正危险的情况：不是数组、含非字符串、
// 空菜单（会让侧栏整体消失）、未知客户类型。**坏 JSON 仍然必须报错**，
// 但报的是「可定位的内部错误」，不是静默降级为默认菜单——静默降级会让
// 「某分群菜单被悄悄换掉」长期无人发现。
//
// # 并发与唯一性
//
// 「每个 customer_type 只有一份模板」由库上的 `uk_customer_type` 保证。
// 仓储的 Save 契约是**原子 upsert**（`INSERT ... ON DUPLICATE KEY UPDATE`
// 且 version 自增），服务层不采用「先读后写」：两个管理员同时保存时，
// 先读后写会让后提交的一方整体覆盖前一方且版本号不递增，缓存键不变、
// 前端仍拿旧菜单。原子 upsert 让每次保存都得到一个新版本号，缓存自然失效。
//
// 读路径额外做重复行检测：唯一键理论上排除了重复，但 ETL 可能在建唯一键
// 之前灌数、或有人绕过约束改表。检测到重复时报错而不是随意挑一行——
// 挑一行意味着「同一用户两次请求可能拿到两份不同菜单」。

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"caiwu/reconstruction/internal/platform/errs"
)

// ErrMenuProfileNotFound 表示该客户类型没有配置菜单模板。
//
// 用哨兵而不是只给业务码：调用方需要区分「确实没配置（客户端应回落默认
// 菜单）」与「查询失败（应重试）」，并能用 errors.Is 分支。
var ErrMenuProfileNotFound = errors.New("serviceconsole: 客户类型没有菜单模板")

// ErrMenuProfileDuplicate 表示同一客户类型出现了多份模板行（脏数据）。
//
// 这只是服务层的**检测结果**；对外仍包装为内部错误，调用方不应据此
// 自行挑一行继续，而应让运维修复数据。
var ErrMenuProfileDuplicate = errors.New("serviceconsole: 同一客户类型存在多份菜单模板")

// MenuProfileRepository 是客户菜单模板的持久化契约。
//
// 适配器必须实现的语义（写进接口，而不是指望每个实现者记住）：
//   - `ListAll` 返回**全部**行；无数据返回空切片而非 nil、不返回错误；
//   - `GetByCustomerType` 无行时返回 `(nil, nil)`，不要返回错误——
//     「没有配置」是正常状态，不是故障；
//   - `Save` 必须是**单条原子 upsert**：不存在则插入（version=1），
//     已存在则覆盖两个 JSON 列并把 version 加一。禁止先 SELECT 再
//     INSERT/UPDATE（并发保存会互相覆盖且版本号停滞）；
//   - `Save` 返回落库后的整行，`UpdatedAt` 必须是库的当前时间，
//     服务层会原样回给调用方与缓存。
type MenuProfileRepository interface {
	// ListAll 返回全部客户类型模板（管理端列表）。
	ListAll(ctx context.Context) ([]MenuProfileRow, error)
	// GetByCustomerType 按客户类型读一份模板；无行返回 (nil, nil)。
	GetByCustomerType(ctx context.Context, customerType string) (*MenuProfileRow, error)
	// Save 原子 upsert 一份模板并返回落库后的行。
	Save(ctx context.Context, in MenuProfileWrite) (*MenuProfileRow, error)
}

// MenuService 是客户菜单模板用例层。
type MenuService struct {
	repo MenuProfileRepository
}

// NewMenuService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等到第一次请求才 panic。
// 漏注入依赖属于装配错误，必须在 `cmd/` 启动阶段暴露。
func NewMenuService(repo MenuProfileRepository) (*MenuService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"serviceconsole: MenuProfileRepository 不能为 nil（服务装配缺失）")
	}
	return &MenuService{repo: repo}, nil
}

// List 返回全部客户类型模板，按 customer_type 升序。
//
// 排序只为让管理端列表与两次请求之间顺序稳定；库的默认返回顺序没有保证。
func (s *MenuService) List(ctx context.Context) ([]MenuProfile, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("serviceconsole: 读取菜单模板失败: %w", err)
	}
	profiles := make([]MenuProfile, 0, len(rows))
	seen := make(map[CustomerType]uint64, len(rows))
	for i := range rows {
		profile, perr := ParseMenuProfileRow(&rows[i])
		if perr != nil {
			return nil, perr
		}
		if prevID, dup := seen[profile.CustomerType]; dup {
			return nil, errs.Newf(errs.CodePLTInternal,
				"serviceconsole: 客户类型 %q 存在多份菜单模板（id=%d 与 id=%d），"+
					"无法确定下发哪一份；请先修复数据",
				profile.CustomerType, prevID, profile.ID).WithCause(ErrMenuProfileDuplicate)
		}
		seen[profile.CustomerType] = profile.ID
		profiles = append(profiles, *profile)
	}
	slices.SortFunc(profiles, func(a, b MenuProfile) int {
		return compareCustomerType(a.CustomerType, b.CustomerType)
	})
	return profiles, nil
}

// Get 读取某客户类型的模板（管理端）。
//
// 与 Resolve 的区别：这里**不回落默认菜单**。管理端需要知道「库里到底有没有
// 这一行」，否则运营永远分不清「我配置的菜单」与「系统默认菜单」。
// 无行返回包装了 ErrMenuProfileNotFound 的 `SVC_REGISTRY_NOT_FOUND`。
func (s *MenuService) Get(ctx context.Context, customerType CustomerType) (*MenuProfile, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := validateCustomerType(customerType); err != nil {
		return nil, err
	}
	row, err := s.repo.GetByCustomerType(ctx, string(customerType))
	if err != nil {
		return nil, fmt.Errorf("serviceconsole: 读取客户类型 %q 的菜单模板失败: %w", customerType, err)
	}
	if row == nil {
		return nil, errs.Newf(errs.CodeSVCRegistryNotFound,
			"客户类型 %q 没有菜单模板", customerType).WithCause(ErrMenuProfileNotFound)
	}
	return ParseMenuProfileRow(row)
}

// Resolve 求值某客户类型的客户端导航（`GET /client/navigation`）。
//
// 三种输入的处理刻意不同：
//   - 未登记的客户类型（含空串）：返回默认菜单。菜单只决定「显示哪些入口」，
//     不是授权；把它判成 403/500 会让升级期间 customer_type 尚未回填的老用户
//     直接看不到侧栏。真正能做什么仍由 FilterActions 与上游能力判定把关。
//   - 已登记但没有模板行：返回默认菜单，IsDefault=true（见 DefaultMenuKeys）。
//   - 有模板行但 JSON 损坏：**报错**。坏 JSON 若降级成默认菜单，运营会以为
//     自己的配置没生效，而实际是数据已损坏。
func (s *MenuService) Resolve(ctx context.Context, customerType CustomerType) (*ResolvedMenu, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if !customerType.Valid() {
		return defaultResolved(customerType), nil
	}
	row, err := s.repo.GetByCustomerType(ctx, string(customerType))
	if err != nil {
		return nil, fmt.Errorf("serviceconsole: 求值客户类型 %q 的导航失败: %w", customerType, err)
	}
	if row == nil {
		return defaultResolved(customerType), nil
	}
	profile, perr := ParseMenuProfileRow(row)
	if perr != nil {
		return nil, perr
	}
	return &ResolvedMenu{
		CustomerType:    profile.CustomerType,
		MenuKeys:        CloneStrings(profile.MenuKeys),
		ActionWhitelist: CloneStrings(profile.ActionWhitelist),
		Version:         profile.Version,
		IsDefault:       false,
	}, nil
}

// ResolveActions 求值某客户类型的导航并把白名单叠加到基础动作集上。
//
// base 由调用方（catalog/provisioning 的模板能力 + 服务状态 + 归属判定）算好；
// 本方法只做「只收紧不放宽」。把导航与动作放进同一个方法，是为了让调用方
// 无法只取菜单而忘记白名单——忘记叠加会让白名单形同虚设。
func (s *MenuService) ResolveActions(
	ctx context.Context, customerType CustomerType, base map[ActionKey]bool,
) (*ResolvedMenu, map[ActionKey]bool, error) {
	menu, err := s.Resolve(ctx, customerType)
	if err != nil {
		return nil, nil, err
	}
	// 先算好再返回：gocritic 的 evalOrder 会提示「在 return 语句里调用可能
	// 有副作用的表达式」，拆开后意图也更清楚（白名单一定是基于这次求值的菜单）。
	actions := menu.FilterActions(base)
	return menu, actions, nil
}

// Save 保存某客户类型的模板（管理端，原子 upsert）。
//
// 先做**整体替换语义**的校验：请求里没有出现的菜单键就等于被删除。
// 之所以不做「按键合并」：菜单顺序是运营配置的一部分，合并会让顺序取决于
// 两次请求的到达次序。运营要恢复某个键，把它重新写进请求即可。
//
// 校验在仓储调用**之前**完成：菜单键非法、动作键未登记、菜单为空、超上限、
// 重复项都在这里被 422 拒绝，绝不把非法配置写进库——库里的脏 JSON 会让
// 每一次导航请求都报错，而修复它需要人工改库。
func (s *MenuService) Save(ctx context.Context, in MenuProfileWrite) (*MenuProfile, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	// 复用领域校验：Save 写入的就是「version=1 的模板」形态
	candidate := &MenuProfile{
		CustomerType:    in.CustomerType,
		MenuKeys:        CloneStrings(in.MenuKeys),
		ActionWhitelist: CloneStrings(in.ActionWhitelist),
		Version:         minMenuProfileVers,
	}
	if err := candidate.Validate(); err != nil {
		return nil, err
	}
	normalized := MenuProfileWrite{
		CustomerType:    in.CustomerType,
		MenuKeys:        CloneStrings(in.MenuKeys),
		ActionWhitelist: CloneStrings(in.ActionWhitelist),
	}
	row, err := s.repo.Save(ctx, normalized)
	if err != nil {
		return nil, fmt.Errorf("serviceconsole: 保存客户类型 %q 的菜单模板失败: %w", in.CustomerType, err)
	}
	if row == nil {
		// 适配器违约返回 (nil,nil)：此时无法回报版本号，前端缓存会失效不一致。
		return nil, errs.New(errs.CodePLTInternal,
			"serviceconsole: 保存菜单模板后适配器返回空行（实现缺陷）")
	}
	return ParseMenuProfileRow(row)
}

// ready 报告服务是否已被正确构造。
//
// 零值 MenuService 不可能持有仓储，放行只会换来 nil 解引用 panic；
// 一个请求的 500 可以定位，进程崩溃会把整批在线请求一起带走。
func (s *MenuService) ready() error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"serviceconsole: MenuService 未初始化（必须用 NewMenuService 构造）")
	}
	return nil
}

// defaultResolved 构造「无模板」时的导航结果。
//
// MenuKeys 每次都返回新切片：调用方可能原地 append 或排序，共享默认菜单
// 的底层数组会污染后续请求。
func defaultResolved(customerType CustomerType) *ResolvedMenu {
	return &ResolvedMenu{
		CustomerType:    customerType,
		MenuKeys:        DefaultMenuKeys(),
		ActionWhitelist: nil,
		Version:         0,
		IsDefault:       true,
	}
}

// compareCustomerType 按字典序比较，只为让列表顺序稳定。
func compareCustomerType(a, b CustomerType) int {
	return cmp.Compare(a, b)
}

// validateCustomerType 校验管理端传入的客户类型。
func validateCustomerType(customerType CustomerType) error {
	if !customerType.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"客户类型非法：%q（仅支持 personal / enterprise / channel）", customerType)
	}
	return nil
}
