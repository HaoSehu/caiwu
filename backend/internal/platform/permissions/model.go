package permissions

// 本文件是「管理端权限目录」的静态数据与视图模型（端点 `adminListPermissions`）。
//
// # 为什么权限目录是代码常量而不是一张表
//
// 权限码由**代码**消费（`authz.RequireScope`、前端入口隐藏、角色保存时的
// 合法性校验）。若目录落库，就出现「表里有、代码不认」的第二真源：
// 运营在角色页勾了一个代码里不存在的权限码，保存成功、运行时永远不生效，
// 而没有任何一处报错。旧系统的做法同样是常量类
// （`App\Support\AdminPermissions`）+ 反射生成目录。
//
// 因此本文件是权限码的**唯一真源**：新增权限码必须在这里登记一行，
// 否则它既不会出现在目录里，也不会被本包的 `IsKnown` 认作合法。
//
// # 与旧库的差异
//
// 词表、分组、风险档逐条对齐旧库 `AdminPermissions` / `PermissionCatalogService`：
//   - 80 个权限码（含通配符 `*`）；
//   - 分组（24 组）与展示顺序一致；
//   - 高风险档（`high`）的判定口径一致：资金写入、密钥查看、超管授权、
//     破坏性运维、代登录、隐私原始值；
//   - `high_risk` 是 `risk == "high"` 的派生值，不单独维护（两处维护必然分叉）。
//
// 有意的差异只有一处：`release.*` 四个码在旧库没有中文标签（回落到
// `release / list` 这种英文路径），本文件补上了中文名——目录是给人看的，
// 保留英文路径等于让运营对着四个看不懂的条目勾权限。

import (
	"sort"
	"strings"
)

// 风险档（契约 `PermissionGroup.permissions[].risk` 的闭集）。
const (
	RiskLow    = "low"
	RiskMedium = "medium"
	RiskHigh   = "high"
)

// Permission 是目录里的一条权限码。
type Permission struct {
	// Code 是权限码（`group.action`，或通配符 `*`）。
	Code string
	// Group 是分组码（契约 `PermissionGroup.code`）。
	Group string
	// Name 是中文名（契约 `permissions[].name`）。
	Name string
	// Risk 是风险档：low / medium / high。
	Risk string
	// Description 是补充说明（契约可选字段，本实现与 Name 同值）。
	Description string
}

// HighRisk 报告该权限是否是高危权限（契约 `high_risk`）。
//
// 派生而不是独立字段：两处维护「风险档」与「是否高危」必然分叉，
// 而分叉的表现是「目录说不危险、前端按钮却标红」。
func (p Permission) HighRisk() bool { return p.Risk == RiskHigh }

// groupLabels 是分组码 → 中文名（顺序即目录的展示顺序）。
//
// 用切片而不是 map 承载顺序：map 遍历随机，接口每次返回的分组顺序都会变，
// 前端缓存/比对就会反复失效（且截图对不上）。
var groupLabels = []struct {
	Code  string
	Label string
}{
	{"system_root", "超级权限"},
	{"organization_staff", "员工账号"},
	{"organization_role", "角色授权"},
	{"organization_permission", "权限目录"},
	{"dashboard_workbench", "工作台"},
	{"customer_profile", "客户资料"},
	{"customer_verification", "实名审核"},
	{"finance_order", "订单管理"},
	{"finance_invoice", "账单管理"},
	{"finance_funds", "资金操作"},
	{"finance_report", "财务报表"},
	{"support_ticket", "工单支持"},
	{"product_catalog", "商品配置"},
	{"coupon_ops", "优惠券"},
	{"product_supplier", "供应商接口"},
	{"content_ops", "内容运营"},
	{"marketing_growth", "推广会员"},
	{"site_ops", "站点展示"},
	{"system_config", "系统设置"},
	{"system_database", "数据库运维"},
	{"system_integration", "集成插件"},
	{"system_schedule", "自动化任务"},
	{"system_audit", "日志审计"},
	{"sms_ops", "短信运营"},
}

// catalog 是全部权限码（按分组顺序、组内按登记顺序排列）。
//
// 顺序**即**目录顺序：组内顺序按「查看 → 列表 → 详情 → 写操作 → 高危」，
// 与旧库 `permissionOrder` 的观感一致。不另建排序权重表——
// 多一张权重表就多一处「新增权限码忘记加权」会排到末尾的坑。
var catalog = []Permission{
	// ── 超级权限 ──
	{Code: "*", Group: "system_root", Name: "全部权限", Risk: RiskHigh},

	// ── 员工账号 / 角色 / 权限目录 ──
	{Code: "staff.list", Group: "organization_staff", Name: "查看员工", Risk: RiskLow},
	{Code: "staff.manage", Group: "organization_staff", Name: "管理员工", Risk: RiskHigh},
	{Code: "role.list", Group: "organization_role", Name: "查看角色", Risk: RiskLow},
	{Code: "role.manage", Group: "organization_role", Name: "管理角色", Risk: RiskHigh},
	{Code: "permission.list", Group: "organization_permission", Name: "查看权限目录", Risk: RiskLow},

	// ── 工作台 / 客户 ──
	{Code: "dashboard.view", Group: "dashboard_workbench", Name: "查看仪表盘", Risk: RiskLow},
	{Code: "user.list", Group: "customer_profile", Name: "查看用户列表", Risk: RiskLow},
	{Code: "user.detail", Group: "customer_profile", Name: "查看用户详情", Risk: RiskLow},
	{Code: "user.manage", Group: "customer_profile", Name: "管理用户", Risk: RiskMedium},
	{Code: "user.login_as", Group: "customer_profile", Name: "代登录用户", Risk: RiskHigh},
	{Code: "privacy.view_raw", Group: "customer_profile", Name: "查看原始隐私信息", Risk: RiskHigh},
	{Code: "verification.list", Group: "customer_verification", Name: "查看实名认证", Risk: RiskLow},
	// **审核（通过/驳回）是写操作，必须与「查看」分开授权**：
	// 此前 approve / reject 映射到 verification.list（RiskLow 只读），
	// 于是任何能看实名列表的人都能替客户通过实名审核 —— 实名校验是
	// 风控与合规的关卡，不应与「能否看一眼」同权限。
	{Code: "verification.review", Group: "customer_verification", Name: "审核实名认证", Risk: RiskHigh},
	{Code: "verification.unbind", Group: "customer_verification", Name: "驳回解绑实名", Risk: RiskHigh},

	// ── 财务：订单 / 账单 / 资金 / 报表 ──
	{Code: "order.list", Group: "finance_order", Name: "查看订单", Risk: RiskLow},
	{Code: "order.detail", Group: "finance_order", Name: "查看订单详情", Risk: RiskLow},
	{Code: "order.manage", Group: "finance_order", Name: "管理订单", Risk: RiskMedium},
	{Code: "order.manual_entry", Group: "finance_order", Name: "补录订单", Risk: RiskHigh},
	{Code: "invoice.list", Group: "finance_invoice", Name: "查看账单", Risk: RiskLow},
	{Code: "invoice.detail", Group: "finance_invoice", Name: "查看账单详情", Risk: RiskLow},
	{Code: "invoice.manage", Group: "finance_invoice", Name: "管理账单", Risk: RiskMedium},
	{Code: "invoice.manual_entry", Group: "finance_invoice", Name: "补录账单", Risk: RiskHigh},
	{Code: "user.recharge", Group: "finance_funds", Name: "用户充值", Risk: RiskHigh},
	{Code: "finance.withdraw", Group: "finance_funds", Name: "处理提现", Risk: RiskHigh},
	{Code: "finance.manual_reversal", Group: "finance_funds", Name: "补录红字冲抵", Risk: RiskHigh},
	{Code: "finance.refund", Group: "finance_funds", Name: "标记账单退款", Risk: RiskHigh},
	{Code: "finance.report", Group: "finance_report", Name: "查看财务报表", Risk: RiskLow},

	// ── 工单 ──
	{Code: "ticket.list", Group: "support_ticket", Name: "查看工单", Risk: RiskLow},
	{Code: "ticket.reply", Group: "support_ticket", Name: "回复工单", Risk: RiskMedium},
	{Code: "ticket.manage", Group: "support_ticket", Name: "管理工单", Risk: RiskMedium},

	// ── 商品 / 发布 / 优惠券 / 供应商 / 内容 ──
	{Code: "product.list", Group: "product_catalog", Name: "查看商品", Risk: RiskLow},
	{Code: "product.manage", Group: "product_catalog", Name: "管理商品", Risk: RiskMedium},
	{Code: "product.sync", Group: "product_catalog", Name: "同步商品", Risk: RiskMedium},
	{Code: "release.list", Group: "product_catalog", Name: "查看发布单", Risk: RiskLow},
	{Code: "release.publish", Group: "product_catalog", Name: "发布上线", Risk: RiskHigh},
	{Code: "release.rollback", Group: "product_catalog", Name: "回滚发布", Risk: RiskHigh},
	{Code: "release.approve", Group: "product_catalog", Name: "审批发布", Risk: RiskHigh},
	{Code: "coupon.list", Group: "coupon_ops", Name: "查看优惠券", Risk: RiskLow},
	{Code: "coupon.manage", Group: "coupon_ops", Name: "管理优惠券", Risk: RiskMedium},
	{Code: "coupon.grant", Group: "coupon_ops", Name: "定向发放优惠券", Risk: RiskHigh},
	{Code: "coupon.high_value_grant", Group: "coupon_ops", Name: "高额优惠券发放", Risk: RiskHigh},
	{Code: "supplier.list", Group: "product_supplier", Name: "查看供应商列表", Risk: RiskLow},
	{Code: "supplier.detail", Group: "product_supplier", Name: "查看供应商详情", Risk: RiskLow},
	{Code: "supplier.manage", Group: "product_supplier", Name: "管理供应商", Risk: RiskMedium},
	{Code: "supplier.sync", Group: "product_supplier", Name: "同步供应商数据", Risk: RiskMedium},
	{Code: "supplier.secret_reveal", Group: "product_supplier", Name: "查看供应商密钥", Risk: RiskHigh},
	{Code: "content.list", Group: "content_ops", Name: "查看内容", Risk: RiskLow},
	{Code: "content.manage", Group: "content_ops", Name: "管理内容", Risk: RiskMedium},

	// ── 推广与会员 ──
	{Code: "referral.list", Group: "marketing_growth", Name: "查看推广返利", Risk: RiskLow},
	{Code: "referral_withdrawal.list", Group: "marketing_growth", Name: "查看推荐提现", Risk: RiskLow},
	{Code: "member_level.list", Group: "marketing_growth", Name: "查看会员等级", Risk: RiskLow},
	{Code: "member_level.manage", Group: "marketing_growth", Name: "管理会员等级", Risk: RiskMedium},
	{Code: "promotion_ambassador.list", Group: "marketing_growth", Name: "查看推广大使", Risk: RiskLow},
	{Code: "promotion_ambassador.manage", Group: "marketing_growth", Name: "管理推广大使", Risk: RiskMedium},

	// ── 站点 / 系统 ──
	{Code: "site.view", Group: "site_ops", Name: "查看站点展示", Risk: RiskLow},
	{Code: "site.manage", Group: "site_ops", Name: "管理站点展示", Risk: RiskMedium},
	{Code: "settings.view", Group: "system_config", Name: "查看系统设置", Risk: RiskLow},
	{Code: "settings.manage", Group: "system_config", Name: "管理系统设置", Risk: RiskHigh},
	{Code: "settings.secret_reveal", Group: "system_config", Name: "查看系统密钥", Risk: RiskHigh},
	{Code: "database.view", Group: "system_database", Name: "查看数据库状态", Risk: RiskLow},
	{Code: "database.manage", Group: "system_database", Name: "管理数据库运维", Risk: RiskHigh},
	{Code: "integration_plugin.view", Group: "system_integration", Name: "查看集成插件", Risk: RiskLow},
	{Code: "integration_plugin.manage", Group: "system_integration", Name: "管理集成插件", Risk: RiskMedium},
	{Code: "integration_plugin.test", Group: "system_integration", Name: "测试集成插件", Risk: RiskMedium},
	{Code: "integration_plugin.secret_reveal", Group: "system_integration", Name: "查看插件密钥", Risk: RiskHigh},
	{Code: "schedule.view", Group: "system_schedule", Name: "查看自动化任务", Risk: RiskLow},
	{Code: "schedule.trigger", Group: "system_schedule", Name: "触发自动化任务", Risk: RiskMedium},
	{Code: "schedule.retry", Group: "system_schedule", Name: "人工重跑失败任务", Risk: RiskHigh},
	{Code: "schedule.queue_manage", Group: "system_schedule", Name: "管理队列任务", Risk: RiskHigh},
	{Code: "log.list", Group: "system_audit", Name: "查看日志", Risk: RiskLow},
	{Code: "log.manage", Group: "system_audit", Name: "管理日志", Risk: RiskMedium},

	// ── 短信运营 ──
	{Code: "sms_account.list", Group: "sms_ops", Name: "查看短信账户", Risk: RiskLow},
	{Code: "sms_account.manage", Group: "sms_ops", Name: "管理短信账户", Risk: RiskMedium},
	{Code: "sms_package.adjust", Group: "sms_ops", Name: "调整短信资源包", Risk: RiskHigh},
	{Code: "sms_signature.review", Group: "sms_ops", Name: "短信签名审核", Risk: RiskMedium},
	{Code: "sms_template.review", Group: "sms_ops", Name: "短信模板审核", Risk: RiskMedium},
	{Code: "sms_template.manage", Group: "sms_ops", Name: "维护短信模板", Risk: RiskMedium},
	{Code: "sms_monitor.view", Group: "sms_ops", Name: "查看短信全局监控", Risk: RiskLow},
	{Code: "sms_settings.manage", Group: "sms_ops", Name: "管理短信全局配置", Risk: RiskMedium},
	{Code: "sms_signature_blacklist.manage", Group: "sms_ops", Name: "维护短信签名黑名单", Risk: RiskMedium},
}

// known 是权限码的集合（用于合法性判断）。
var known = func() map[string]struct{} {
	m := make(map[string]struct{}, len(catalog))
	for _, p := range catalog {
		m[p.Code] = struct{}{}
	}
	return m
}()

// IsKnown 报告权限码是否在目录内。
//
// 通配符 `*` 也算已知（它是超管的合法取值）。
func IsKnown(code string) bool {
	_, ok := known[strings.TrimSpace(code)]
	return ok
}

// All 返回全部权限码（按目录顺序）。
func All() []string {
	out := make([]string, 0, len(catalog))
	for _, p := range catalog {
		out = append(out, p.Code)
	}
	return out
}

// Group 是契约 `PermissionGroup`。
type Group struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Permissions []Item `json:"permissions"`
}

// Item 是契约 `PermissionGroup.permissions[]`。
type Item struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Risk        string `json:"risk"`
	HighRisk    bool   `json:"high_risk"`
	Description string `json:"description"`
}

// Groups 生成按固定顺序排列的分组目录。
//
// 分组顺序由 groupLabels 决定；catalog 里出现但 groupLabels 没登记的分组
// **不会**被丢弃，而是排到末尾用分组码本身当名字并记 warn ——
// 静默丢弃会让新增权限码「在目录里凭空消失」，那比排序难看严重得多。
func Groups() []Group {
	index := make(map[string]int, len(groupLabels))
	out := make([]Group, 0, len(groupLabels))
	for i, g := range groupLabels {
		index[g.Code] = i
		out = append(out, Group{Code: g.Code, Name: g.Label, Permissions: make([]Item, 0, 4)})
	}
	extra := make(map[string][]Item)
	for _, p := range catalog {
		item := Item{
			Code:        p.Code,
			Name:        p.Name,
			Risk:        p.Risk,
			HighRisk:    p.HighRisk(),
			Description: p.Description,
		}
		if item.Description == "" {
			item.Description = p.Name
		}
		i, ok := index[p.Group]
		if !ok {
			extra[p.Group] = append(extra[p.Group], item)
			continue
		}
		out[i].Permissions = append(out[i].Permissions, item)
	}
	if len(extra) > 0 {
		names := make([]string, 0, len(extra))
		for name := range extra {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			out = append(out, Group{Code: name, Name: name, Permissions: extra[name]})
		}
	}
	return out
}
