package adapter

// 管理端「按分群更新菜单模板」（adminUpdateMenuProfiles）的桥接适配器。
//
// # 对应关系
//
//	MenuProfilesRepo → menuprofiles.Repository（Get / Save）
//
// # 为什么是桥接而不是新的 SQL
//
// 该端点与 `PUT /admin/serviceconsole/menu_profiles/{customerType}`
// （adminSaveMenuProfile）写的是**同一张表、同一套校验、同一条原子 upsert**。
// 在本文件重写一遍 SQL 会制造第二个真源：
//
//   - 校验规则（分群闭集、菜单键字符集/上限/去重、动作键登记）在
//     `internal/serviceconsole` 的 `MenuProfile.Validate` 里；
//   - 落库语义（单条 `INSERT ... ON DUPLICATE KEY UPDATE` + 同事务读回、
//     `action_whitelist_json` 的 NULL 与 `[]` 不可归一）在
//     `ServiceconsoleMenuRepo.Save` 里，并有注释与测试钉死。
//
// 因此本适配器只做**字段搬运与语义翻译**，把读写委托给既有的
// `serviceconsole.MenuService`（经 `MenuProfileRepository` 注入，测试可替换）。
//
// # 域边界
//
// 「域之间不互相 import」的例外点就是 `cmd/adapter`：它本来就 import 各域
// 以满足桥接职责（见 `cmd/adapter/serviceconsole.go` / `content.go` 等）。
// 平台域（`internal/platform/menuprofiles`）自身不 import serviceconsole。
//
// # 校验失败的错误形状
//
// `MenuService.Save` 在写库前完成全部业务校验，失败返回 `*errs.Error`
// （422，带字段级 `errors`）。本适配器**原样透传**——包装成普通 error 会让
// `errs.From` 归一成 500，把「菜单键第 3 项含非法字符」变成「内部错误」。

import (
	"context"
	"errors"

	"caiwu/reconstruction/internal/platform/menuprofiles"
	"caiwu/reconstruction/internal/serviceconsole"
)

// errMenuProfilesRepoNotReady 是零值适配器被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 HTTP 层会被兜底成 500，
// 把「装配漏了」伪装成「服务端 bug」。
var errMenuProfilesRepoNotReady = errors.New(
	"adapter: 菜单模板桥接仓储未初始化（请用 NewMenuProfilesRepo 构造）")

// MenuProfilesRepo 把 `serviceconsole.MenuService` 适配成
// `menuprofiles.Repository`。
//
// 依赖接口而不是具体类型（`*serviceconsole.MenuService`）：
//   - 测试用内存替身就能驱动本适配器，不需要构造完整服务；
//   - 生产装配传入的仍是同一个 `MenuService` 实例（与 adminSaveMenuProfile
//     **共用**，因此两条写路径的校验与版本自增行为必然一致）。
type MenuProfilesRepo struct {
	menus serviceconsole.MenuProfileService
}

// NewMenuProfilesRepo 构造桥接适配器；menus 为 nil 即拒绝（fail-closed）。
func NewMenuProfilesRepo(menus serviceconsole.MenuProfileService) (*MenuProfilesRepo, error) {
	if menus == nil {
		return nil, errors.New(
			"adapter: serviceconsole.MenuProfileService 不能为 nil（MenuProfilesRepo）")
	}
	return &MenuProfilesRepo{menus: menus}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ menuprofiles.Repository = (*MenuProfilesRepo)(nil)

// ready 报告适配器是否已构造。
func (r *MenuProfilesRepo) ready() error {
	if r == nil || r.menus == nil {
		return errMenuProfilesRepoNotReady
	}
	return nil
}

// Get 按分群读一份模板；无行返回 (nil, nil)。
//
// # 为什么用 List 而不是 Get
//
// `serviceconsole.MenuProfileService`（HTTP 层的最小能力接口）只暴露
// List / Resolve / Save；`*MenuService` 上虽然有更精确的 `Get`，但把它
// 加进接口需要改 `internal/serviceconsole/**`，不在本批边界内。
//
// List 的代价可以接受：`uk_customer_type` 保证每个分群至多一行，
// 全表最多三行（personal / enterprise / channel），一次查询 + 两次
// JSON 解析。而收益是**不新造第二套读路径**——坏 JSON 的检测口径
// （报错而不是回落默认菜单）与列表端点完全一致。
//
// 其余错误（坏 JSON 500、存储故障）原样上抛。
func (r *MenuProfilesRepo) Get(
	ctx context.Context, customerType string,
) (*menuprofiles.Profile, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// 空分群不查库：调用方的形状校验会以 422 拒绝；
	// 在这里等价于「没有既有行」。
	if customerType == "" {
		return nil, nil
	}
	profiles, err := r.menus.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range profiles {
		if string(profiles[i].CustomerType) != customerType {
			continue
		}
		return toMenuProfilesProfile(&profiles[i]), nil
	}
	// 还没配置过：不是错误，也不是空模板。
	return nil, nil
}

// Save 原子 upsert 一份模板并返回落库后的行。
//
// 委托给 `MenuService.Save`：校验（422）、原子 upsert（version 自增）、
// 同事务读回与坏数据检测都在那里完成。本方法只搬运字段。
func (r *MenuProfilesRepo) Save(
	ctx context.Context, in menuprofiles.Write,
) (*menuprofiles.Profile, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	profile, err := r.menus.Save(ctx, serviceconsole.MenuProfileWrite{
		CustomerType:    serviceconsole.CustomerType(in.CustomerType),
		MenuKeys:        in.MenuKeys,
		ActionWhitelist: in.ActionWhitelist,
	})
	if err != nil {
		// 校验失败是 *errs.Error（422），原样透传（见文件头）。
		return nil, err
	}
	if profile == nil {
		return nil, errors.New(
			"adapter: serviceconsole.MenuService.Save 返回空行（契约要求返回落库后的整行）")
	}
	return toMenuProfilesProfile(profile), nil
}

// toMenuProfilesProfile 把 serviceconsole 的领域视图搬成本域的视图。
//
// 两个包的类型刻意不互相引用（平台包不 import 业务域），靠这段显式映射
// 连接：任何一边加了字段，这里编译不过，漂移会立刻暴露。
func toMenuProfilesProfile(p *serviceconsole.MenuProfile) *menuprofiles.Profile {
	if p == nil {
		return nil
	}
	return &menuprofiles.Profile{
		ID:              p.ID,
		CustomerType:    string(p.CustomerType),
		MenuKeys:        cloneStringsSlice(p.MenuKeys),
		ActionWhitelist: cloneStringsSlice(p.ActionWhitelist),
		Version:         p.Version,
		CreatedAt:       p.CreatedAt,
		UpdatedAt:       p.UpdatedAt,
	}
}

// cloneStringsSlice 复制字符串切片并**保留 nil**。
//
// 不用 `slices.Clone`：它对 nil 返回 nil、对空切片返回空切片，
// 行为其实一致，但这里显式写出这个不变量，因为白名单的 nil / [] 语义不同
// （见 menuprofiles.Write 的注释）。
func cloneStringsSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
