package menuprofiles

// 本文件是「管理端按分群更新菜单模板」端点（adminUpdateMenuProfiles）的领域模型。
//
// # 覆盖范围（api/openapi.yaml）
//
//	PUT /api/v1/admin/serviceconsole/menu_profiles    adminUpdateMenuProfiles
//	    body: {customer_type, menu_keys}   →  200 MenuProfile
//
// # 与 adminSaveMenuProfile 的关系（本域最重要的一段）
//
// 同一张表 `serviceconsole_customer_menu_profiles` 有两条契约写路径：
//
//	PUT /admin/serviceconsole/menu_profiles                  分群在 body，只有 menu_keys
//	PUT /admin/serviceconsole/menu_profiles/{customerType}   分群在路径，可带 action_whitelist
//
// 后者（adminSaveMenuProfile）已由 `internal/serviceconsole` 实现，校验规则与
// 原子 upsert 都在那边。本端点**不复制**任何校验或 SQL：
//
//   - 校验（分群闭集、菜单键字符集 / 上限 / 重复、动作键登记）复用
//     `MenuService.Save` 的同一条路径；
//   - 落库（单条 INSERT ... ON DUPLICATE KEY UPDATE + 同事务读回）复用同一
//     个适配器（`cmd/adapter/serviceconsole.go`）。
//
// 本包只做三件事：验身份、解析 body、在「不携带 action_whitelist」的前提下
// 保住已有白名单（见下）。域之间不互相 import 的硬规则由 `cmd/adapter` 的
// 桥接实现满足（见 `cmd/adapter/menu_profiles.go`）。
//
// # 为什么必须保住已有白名单
//
// 契约的请求体**没有** action_whitelist。若照搬 MenuService.Save 的
// 「整份替换」语义、把白名单写成 NULL（= 不额外限制），那么一次「只改菜单键」
// 的调用会**放宽**动作权限——菜单隐藏从来不等于授权，而白名单是收紧闸门。
// 因此本端点先读当前行、把白名单原样带回去写。
//
// 代价是一次读-改-写：两位管理员同时修改同一分群时，白名单以先读者的快照
// 为准（后写者的菜单键仍会生效，version 仍由原子 upsert 自增）。这个窗口
// 无法在「不改 serviceconsole 写路径」的前提下消除；而「整份替换成 NULL」
// 会引入静默的权限放宽，两害相权取读-改-写。已记入 coordinatorTodo。
//
// # 为什么没有 404
//
// 本端点不接收资源标识：分群来自 body，且「某个分群还没有模板」不是错误
// （新建即首次配置）。未知分群在写路径上是 **422**（参数非法），不是 404。
// 这也是四类测试里 404 缺席的原因——它在本端点不存在可表达的语义。

import (
	"context"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Profile 是菜单模板的领域视图（**契约字段的子集 + 原样透传**）。
//
// 与 `serviceconsole.MenuProfile` 逐字段对应。本域刻意不复用它的类型：
// 平台包 import 业务域会破坏「域之间不互相 import」；字段搬运由适配器完成，
// 一旦哪边加了字段，适配器编译不过，漂移会立刻暴露。
type Profile struct {
	// ID 是内部自增主键；对外输出为十进制字符串。
	ID uint64
	// CustomerType 是商业分群（closed set 由 serviceconsole 域维护）。
	CustomerType string
	// MenuKeys 按下发顺序保存，**不得排序**：菜单顺序是运营配置的一部分。
	MenuKeys []string
	// ActionWhitelist 为 nil 表示「不额外限制」；非 nil 空切片表示
	// 「明确禁止全部动作」。两者的区别必须原样保留（契约 nullable 数组）。
	ActionWhitelist []string
	// Version 每次保存自增，进前端缓存键。
	Version uint32
	// CreatedAt / UpdatedAt 是库时间。
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Write 是一次保存的写入载荷。
//
// ActionWhitelist 用 nil / 非 nil 区分两种语义（见 Profile 的注释）：
// 适配器必须把 nil 落成 SQL NULL，把空切片落成 JSON `[]`，绝不可归一。
type Write struct {
	CustomerType    string
	MenuKeys        []string
	ActionWhitelist []string
}

// Repository 是菜单模板读写的持久化契约，由 `cmd/adapter` 桥接实现。
//
// 语义要求（写进接口，而不是指望实现者记住）：
//   - Get 无行时返回 `(nil, nil)`——「还没配置」是正常状态，不是故障；
//   - Save 必须是**单条原子 upsert**（version 自增），并返回落库后的整行；
//   - Save 的校验失败以 `*errs.Error`（422）返回，本域原样上抛，不重写文案。
type Repository interface {
	// Get 按分群读一份模板；无行返回 (nil, nil)。
	Get(ctx context.Context, customerType string) (*Profile, error)
	// Save 原子 upsert 并返回落库后的行。
	Save(ctx context.Context, in Write) (*Profile, error)
}

// serviceName 是构造期错误文案前缀。
const serviceName = "menuprofiles"

// missingDep 是构造期缺依赖的错误。
func missingDep(detail string) error {
	return errs.New(errs.CodePLTInternal, serviceName+": "+detail)
}

// cloneStrings 返回独立副本（nil 保持 nil）。
//
// 菜单与白名单会同时被响应体与仓储写入引用；共享底层数组时任何一方的
// `append` 都可能改写到另一方看到的内容。
func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
