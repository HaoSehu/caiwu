// Package serviceconsole 是云控制台域：客户类型菜单模板与由它派生的
// 控制台动作白名单（C-SVC-001~012 的「下发什么」与「允许什么」两半）。
//
// # 域边界
//
// 本域只持久化一张表 `serviceconsole_customer_menu_profiles`。服务详情、
// 电源、重装、VNC、NAT、安全组、流量包、升降配的数据都在 catalog 的
// `service_*` 与 provisioning 的快照表里，本域**只存 ID 与配置**，不复制
// 那些行，也不 import 它们的实现包。
//
// 只依赖标准库、`internal/platform`。仓储接口由 `cmd/` 用 `db/gen` 适配注入，
// 单测用内存替身；跨域的客户类型取值（identity）只以字符串形式流转。
//
// # 核心不变量
//
//  1. **每个 customer_type 只有一份菜单模板**（库上是 `uk_customer_type`）。
//     「两份配置」会让不同请求按行序拿到不同菜单，前端侧栏在两次刷新之间
//     跳变；服务层对读路径也做重复检测，不把唯一性完全托付给库约束。
//  2. **菜单键与动作白名单必须是合法字符串数组**。库里是 JSON 列，历史写口
//     （`ProductRegistryController::saveMenuProfile`）允许绕过校验，脏数据完全
//     可能存在；读取时若容忍坏 JSON，前端拿到的菜单是 `null`/`{}`，`.map`
//     直接抛错 → 整块侧栏白屏，用户以为系统挂了。故读取一律严格解析，
//     坏数据报内部错误（可定位到具体字段），绝不静默降级成空数组。
//  3. **菜单隐藏不等于授权**。菜单键只决定「显示哪些入口」，动作是否可用
//     仍由能力、状态与资源归属判定；本域的白名单只能在上游判定结果上
//     **收紧**，不能放宽（见 FilterActions）。
//  4. **未配置 ≠ 不允许**：某客户类型没有模板行时回落到默认菜单（与旧系统
//     `CustomerMenuProfile::defaultMenuKeys()` 一致），避免升级后侧栏整体消失；
//     动作白名单为 NULL 表示「不额外限制」，空数组才表示「一个动作都不给」。
//     两者必须区分——把 NULL 与空数组当同一件事，会让「未配置的分群」突然
//     失去全部控制台操作。
//  5. 本域没有金额列；若将来出现按动作计费的配置，金额一律 int64 分。
package serviceconsole

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// CustomerType 是商业分群（旧 `CustomerMenuProfile::TYPE_*`）。
//
// 用闭集枚举而不是裸字符串：菜单模板按它唯一键落库，写成 "Person" 或
// "person " 会各自建出一行，而查询永远命中不到；闭集让写路径在入口就拒绝。
//
// 注意：identity 域新增分群时，必须同步在此登记。未登记的分群在客户端
// 导航读路径上会拿到默认菜单（见 MenuService.Resolve），不会白屏，但管理端
// 无法为它保存模板——这是刻意的：先登记枚举，再放开配置。
type CustomerType string

const (
	// CustomerPersonal 个人客户
	CustomerPersonal CustomerType = "personal"
	// CustomerEnterprise 企业客户
	CustomerEnterprise CustomerType = "enterprise"
	// CustomerChannel 渠道客户
	CustomerChannel CustomerType = "channel"
)

// Valid 报告分群是否在闭集内。
func (c CustomerType) Valid() bool {
	switch c {
	case CustomerPersonal, CustomerEnterprise, CustomerChannel:
		return true
	default:
		return false
	}
}

// ActionKey 是控制台动作键（旧 `ConsoleActionPolicy::ACTION_*`）。
//
// 键值必须与既有前端契约保持一致：前端用这些字符串判断按钮可用性，
// 重构期改名会把按旧键缓存的前端打散。动作键是**机器码**，不是中文标签。
type ActionKey string

const (
	// ActionRefresh 刷新服务状态
	ActionRefresh ActionKey = "refresh"
	// ActionModuleStatus 查看模块状态（C-SVC-014）
	ActionModuleStatus ActionKey = "module_status"
	// ActionPowerStatus 查看电源状态
	ActionPowerStatus ActionKey = "power_status"
	// ActionPower 开机/关机/重启（C-SVC-004）
	ActionPower ActionKey = "power"
	// ActionPasswordReset 重置密码（C-SVC-005）
	ActionPasswordReset ActionKey = "password_reset"
	// ActionReinstall 重装系统（C-SVC-006）
	ActionReinstall ActionKey = "reinstall"
	// ActionTrafficPackage 购买流量包（C-SVC-013）
	ActionTrafficPackage ActionKey = "traffic_package"
	// ActionVNC 打开 VNC（C-SVC-007）
	ActionVNC ActionKey = "vnc"
)

// knownActions 是动作键的注册表。
//
// 用 map 而不是 switch：Valid 会被批量过滤（FilterActions）反复调用，
// map 命中比逐个比较更直观；同时这张表也是写路径拒绝未知动作键的依据。
var knownActions = map[ActionKey]struct{}{
	ActionRefresh:        {},
	ActionModuleStatus:   {},
	ActionPowerStatus:    {},
	ActionPower:          {},
	ActionPasswordReset:  {},
	ActionReinstall:      {},
	ActionTrafficPackage: {},
	ActionVNC:            {},
}

// Valid 报告动作键是否已登记。未登记的动作键一律视为不可用（fail-closed），
// 因为「不认识」不等于「允许」。
func (a ActionKey) Valid() bool {
	_, ok := knownActions[a]
	return ok
}

// 输入规模上限。
//
// 菜单与白名单会整份下发到前端，也会进缓存键；不设上限时一次恶意/误操作
// 写入十万个键，所有客户类型的导航请求都会跟着变慢。上限选取：现有默认
// 菜单 15 项、动作键 8 个，留出充足余量。
const (
	maxMenuKeys        = 64
	maxActionKeys      = 32
	maxMenuKeyLen      = 64
	maxDetailRawLen    = 64
	minMenuProfileVers = 1
)

// MenuProfileRow 是菜单模板的**持久化视图**（JSON 列保持原样）。
//
// 为什么不让适配器直接解析：解析必须同时完成「合法的字符串数组」与
// 「业务不变量」两层校验，放在本域才能被单测直接驱动；适配器只负责把
// `db/gen` 的行搬过来，不承担业务判断（否则每条 SQL 实现都要各写一遍）。
type MenuProfileRow struct {
	ID           uint64
	CustomerType string
	// MenuKeysJSON 对应 `menu_keys_json`，库约束保证是 ARRAY，但不保证元素类型
	MenuKeysJSON json.RawMessage
	// ActionWhitelistJSON 对应 `action_whitelist_json`；SQL NULL 时为 nil
	ActionWhitelistJSON json.RawMessage
	Version             uint32
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// MenuProfileWrite 是保存菜单模板的写入载荷（已归一化）。
//
// ActionWhitelist 为 nil 表示「不额外限制」（落库 SQL NULL）；非 nil 的
// 空切片表示「明确限制且一个动作都不允许」。接口用 nil/非 nil 表达这层
// 区别，而不是再加一个布尔开关——两个字段表达同一件事时，总有一天会矛盾。
type MenuProfileWrite struct {
	CustomerType    CustomerType
	MenuKeys        []string
	ActionWhitelist []string
}

// MenuProfile 是菜单模板的领域视图（已解析、已校验）。
type MenuProfile struct {
	ID           uint64
	CustomerType CustomerType
	// MenuKeys 按下发顺序保存，不能排序：菜单顺序是运营配置的一部分
	MenuKeys []string
	// ActionWhitelist 为 nil 表示不额外限制；非 nil 空切片表示禁止全部动作
	ActionWhitelist []string
	Version         uint32
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// ResolvedMenu 是**客户端导航**的求值结果（对应 `GET /client/navigation`）。
type ResolvedMenu struct {
	CustomerType CustomerType
	MenuKeys     []string
	// ActionWhitelist 语义同 MenuProfile
	ActionWhitelist []string
	Version         uint32
	// IsDefault 表示该分群没有模板行、用了默认菜单
	IsDefault bool
}

// DefaultMenuKeys 返回未配置分群使用的默认一级菜单键。
//
// 必须与当前控制台静态路由保持一致，且**必须包含 help**：菜单裁剪只认下发键，
// 旧系统曾因默认列表漏掉 'help' 让「帮助中心」对全部客户从侧栏消失。
func DefaultMenuKeys() []string {
	return []string{
		"dashboard",
		"services",
		"sms",
		"orders",
		"invoices",
		"payments",
		"recharges",
		"coupons",
		"tickets",
		"notices",
		"help",
		"referral",
		"api-keys",
		"api-docs",
		"profile",
	}
}

// CloneStrings 返回字符串切片的独立副本（nil 保持 nil）。
//
// 菜单会被多处引用（缓存、响应体、策略求值），共享底层数组时任何一处
// `append` 都可能改写到别的调用方看到的菜单；nil 与空切片的区别也不能丢。
func CloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// Validate 是**写路径**的完整校验：结构、字符集、规模上限、重复项。
//
// 写路径严格、读路径只求「不白屏」，这个不对称是刻意的（见 validateStored）：
// 管理端填错时应当立刻 422 指出哪个键不合法，而不是让它落库后在每次导航
// 请求上炸出一个 500。
func (m *MenuProfile) Validate() error {
	if err := m.validateStored(); err != nil {
		return err
	}
	if len(m.MenuKeys) > maxMenuKeys {
		return errs.Newf(errs.CodePLTValidationFailed, "菜单键超过上限：%d > %d", len(m.MenuKeys), maxMenuKeys)
	}
	seen := make(map[string]struct{}, len(m.MenuKeys))
	for i, key := range m.MenuKeys {
		if err := validateMenuKey(i, key); err != nil {
			return err
		}
		if _, dup := seen[key]; dup {
			// 重复键会让前端渲染出两个相同入口，也说明写入口没做去重
			return errs.Newf(errs.CodePLTValidationFailed, "菜单键重复：%q", key)
		}
		seen[key] = struct{}{}
	}
	if m.ActionWhitelist != nil {
		if len(m.ActionWhitelist) > maxActionKeys {
			return errs.Newf(errs.CodePLTValidationFailed,
				"动作白名单超过上限：%d > %d", len(m.ActionWhitelist), maxActionKeys)
		}
		seenAction := make(map[string]struct{}, len(m.ActionWhitelist))
		for i, key := range m.ActionWhitelist {
			if err := validateActionKey(i, key); err != nil {
				return err
			}
			if _, dup := seenAction[key]; dup {
				return errs.Newf(errs.CodePLTValidationFailed, "动作白名单重复：%q", key)
			}
			seenAction[key] = struct{}{}
		}
	}
	return nil
}

// validateStored 是**读路径**的最小校验。
//
// 只拦「会让前端白屏或语义彻底失效」的情况：未知客户类型、空菜单、坏版本号。
// **不在这里**检查字符集、长度上限与重复键——这些是写路径该拒绝的配置质量
// 问题，读到它们时前端最多渲染得难看，而把它们升级成 500 会让该分群的全部
// 用户连侧栏都拿不到。库约束（ck_menu_keys_array）已保证结构和版本下界，
// 这里再兜一次是为了不依赖「数据库一定装了 CHECK」这个前提。
func (m *MenuProfile) validateStored() error {
	if m == nil {
		return errs.New(errs.CodePLTValidationFailed, "菜单模板不能为空")
	}
	if !m.CustomerType.Valid() {
		// 未登记的分群在导航读路径上走默认菜单；能走到这里说明是「有模板行但
		// 类型不在闭集内」，属于数据与本域枚举漂移，必须报出来。
		return errs.Newf(errs.CodePLTValidationFailed, "客户类型非法：%q", m.CustomerType)
	}
	if len(m.MenuKeys) == 0 {
		// 空菜单会让侧栏整体消失，用户会以为「功能被下架」
		return errs.New(errs.CodePLTValidationFailed, "菜单键不能为空")
	}
	if m.Version < minMenuProfileVers {
		return errs.Newf(errs.CodePLTValidationFailed, "模板版本非法：%d（必须 >= %d）",
			m.Version, minMenuProfileVers)
	}
	return nil
}

// validateMenuKey 校验单个菜单键。
//
// 字符集收紧到小写字母/数字/`-`/`_`：前端维护 key→路由的静态映射，
// 带空格或中文的键永远映射不到路由，却仍会作为「看不见的入口」占位；
// 存量 0 行（MIGRATION-MAP §菜单），收紧不会阻断 ETL。
func validateMenuKey(index int, key string) error {
	if key == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "菜单键第 %d 项为空", index)
	}
	if len(key) > maxMenuKeyLen {
		return errs.Newf(errs.CodePLTValidationFailed, "菜单键第 %d 项过长：%d > %d",
			index, len(key), maxMenuKeyLen)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return errs.Newf(errs.CodePLTValidationFailed,
				"菜单键 %q 含非法字符（仅允许小写字母、数字、-、_）", key)
		}
	}
	return nil
}

// validateActionKey 校验单个动作白名单项（**写路径**）。
//
// 只接受已登记的动作键：写进一个前端不认识的键，等于给运营一个「看起来
// 配了、实际永远不生效」的开关。读路径相反——历史白名单里可能残留已下线
// 的动作键，读到它们不能报错（否则整条导航请求 500），它们只是永远匹配
// 不到任何已登记动作。
func validateActionKey(index int, key string) error {
	if key == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "动作白名单第 %d 项为空", index)
	}
	if !ActionKey(key).Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"动作白名单第 %d 项是未登记的动作键：%q", index, key)
	}
	return nil
}

// ParseMenuProfileRow 把持久化行解析并校验为领域视图。
//
// 坏数据一律报 `PLT_INTERNAL`（detail 不进响应，但会进日志与 cause），
// 而不是回落默认菜单：静默降级会让「某个分群的菜单被悄悄改掉」长期无人发现。
func ParseMenuProfileRow(row *MenuProfileRow) (*MenuProfile, error) {
	if row == nil {
		return nil, errs.New(errs.CodePLTInternal, "serviceconsole: 菜单模板行为空（适配器缺陷）")
	}
	// TrimSpace 是读路径的容错：ETL 从旧库整列拷贝时可能带上首尾空白（旧列是
	// VARCHAR 且无 CHECK），而唯一键按字节比较，空白会让「personal」查不到行、
	// 该分群整体回落默认菜单。去掉空白后若仍不在闭集内，validateStored 会报错。
	ct := CustomerType(strings.TrimSpace(row.CustomerType))
	menuKeys, err := parseJSONStringArray("menu_keys_json", row.MenuKeysJSON)
	if err != nil {
		return nil, wrapCorrupt(row.CustomerType, "menu_keys_json", err)
	}
	whitelist, err := ParseActionWhitelistJSON(row.ActionWhitelistJSON)
	if err != nil {
		return nil, wrapCorrupt(row.CustomerType, "action_whitelist_json", err)
	}
	profile := &MenuProfile{
		ID:              row.ID,
		CustomerType:    ct,
		MenuKeys:        menuKeys,
		ActionWhitelist: whitelist,
		Version:         row.Version,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	}
	// 读路径只做最小校验（见 validateStored）：历史写口未校验过的配置
	// 可能风格不佳，但那不该变成 500 把整块侧栏带走。真正的非法数据
	// （坏 JSON、空菜单、未知客户类型）在上一步已经拦下。
	if verr := profile.validateStored(); verr != nil {
		return nil, errs.Newf(errs.CodePLTInternal, "serviceconsole: 客户类型 %q 的菜单模板非法：%s",
			row.CustomerType, verr.Error()).WithCause(verr)
	}
	return profile, nil
}

// wrapCorrupt 给 JSON 解析错误补上「哪一行、哪个字段」的定位信息。
//
// 解析函数只会返回业务错误（*errs.Error），因此直接取 Detail 拼接即可；
// 保留 cause 链让日志能拿到原始错误类型。
func wrapCorrupt(customerType, field string, cause error) error {
	detail := ""
	if e := errs.As(cause); e != nil {
		detail = e.Detail
	}
	return errs.Newf(errs.CodePLTInternal, "serviceconsole: 客户类型 %q 的 %s 无法解析：%s",
		customerType, field, detail).WithCause(cause)
}

// parseJSONStringArray 严格解析「JSON 字符串数组」。
//
// 为什么先看首字符再 Unmarshal：`json.Unmarshal` 对 `null` 不报错（得到 nil），
// 对 `["a",null]` 也不报错（null 落成空串）。前者会让「menu_keys=null」这种
// 脏数据变成空菜单（前端白屏），后者会注入一个空菜单键。先确认是数组，
// 再逐项拒绝空串，两层都不能省。
func parseJSONStringArray(field string, raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errs.Newf(errs.CodePLTInternal, "%s 不是 JSON 数组：%s",
			field, abbreviateRaw(trimmed))
	}
	var items []string
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, errs.Newf(errs.CodePLTInternal, "%s 含非字符串元素：%s",
			field, abbreviateRaw(trimmed))
	}
	out := make([]string, 0, len(items))
	for i, item := range items {
		v := strings.TrimSpace(item)
		if v == "" {
			return nil, errs.Newf(errs.CodePLTInternal, "%s[%d] 为空字符串", field, i)
		}
		out = append(out, v)
	}
	return out, nil
}

// ParseActionWhitelistJSON 解析动作白名单。
//
// SQL NULL（nil）、空字节、JSON 字面量 `null` 都表示「不额外限制」，返回
// `(nil, nil)`；其余必须是字符串数组。空数组 `[]` 返回非 nil 的空切片，
// 表示「明确不允许任何动作」——这两者绝不能混为一谈。
func ParseActionWhitelistJSON(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	return parseJSONStringArray("action_whitelist_json", trimmed)
}

// abbreviateRaw 截断原始 JSON 文本，避免把整份脏数据塞进错误文案。
func abbreviateRaw(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "<空>"
	}
	if len(text) > maxDetailRawLen {
		return text[:maxDetailRawLen] + "…"
	}
	return text
}

// AllowsAction 报告该模板是否允许某个动作。
//
// 语义是**只收紧不放宽**：白名单为 nil 时返回该动作键是否有效（未登记的动作
// 键仍然拒绝，fail-closed）；白名单非 nil 时只有明确列出的动作才允许。
func (m *MenuProfile) AllowsAction(action ActionKey) bool {
	if m == nil || !action.Valid() {
		return false
	}
	if m.ActionWhitelist == nil {
		return true
	}
	for _, key := range m.ActionWhitelist {
		if ActionKey(key) == action {
			return true
		}
	}
	return false
}

// AllowsAction 报告求值后的导航是否允许某个动作。
func (r *ResolvedMenu) AllowsAction(action ActionKey) bool {
	if r == nil || !action.Valid() {
		return false
	}
	if r.ActionWhitelist == nil {
		return true
	}
	for _, key := range r.ActionWhitelist {
		if ActionKey(key) == action {
			return true
		}
	}
	return false
}

// FilterActions 把白名单叠加到「能力 + 状态」的判定结果上（C-SVC-012）。
//
// 入参 base 已由调用方按模板能力、服务状态与资源归属算好；本函数只做
// 逻辑与，绝不把 base 里的 false 变成 true。返回新 map，不修改入参——
// 调用方可能缓存 base 供多个客户类型复用，原地修改会互相污染。
func (r *ResolvedMenu) FilterActions(base map[ActionKey]bool) map[ActionKey]bool {
	out := make(map[ActionKey]bool, len(base))
	for action, allowed := range base {
		out[action] = allowed && r.AllowsAction(action)
	}
	return out
}
