package schedule

// 本文件是系统内置定时任务的**注册表**（代码常量），对应旧系统的
// `app/Services/Automation/Heartbeat/Providers/CoreScheduledTaskProvider.php`。
//
// # 为什么是常量而不是表
//
// 见包注释「任务清单从哪来」：两库都没有任务定义表，旧系统也把清单写在代码里。
// 迁移期照抄这份清单是**唯一不改行为**的做法：把清单搬进新表需要同时定义
// 「谁写、谁读、改了怎么下发到调度器」，而 Go 侧的调度器还不存在。
//
// # 与旧系统的逐条对应
//
//	key                                 旧触发器                              旧 lockTtl  人工触发
//	service-auto-renew                  everyTicks(4)                            960       是
//	referral-release-rewards            everyTicks(1)                           1200       是
//	service-lifecycle-maintenance       automation(每15分)                       960       是
//	billing-maintenance                 automation(每小时)                      1800       是
//	log-archive                         cron 0 2 * * *                          3660      **否**
//	log-capacity-guard                  everyTicks(24)                           180       是
//	log-archive-health                  everyTicks(4)                            360       是
//	mix-restore-replay                  everyTicks(1)                            360       是
//	finance-ledger-audit                cron 15 4 * * *                          900       是
//	finance-account-balance-reconcile   cron 45 4 * * *                          420       是
//	finance-payment-structure-audit     cron 0 5 * * *                           420       是
//	finance-hot-standby-drift           cron 15 5 * * *                          420       是
//	finance-operations-prune            cron 30 4 * * *                          420       是
//	open-api-call-log-prune             cron 45 3 * * *                          420       是
//	stale-record-prune                  cron 30 3 * * *                          900       是
//	ticket-auto-close                   automation(每小时)                      1200       是
//	order-cleanup                       automation(每15分)                       960       是
//	site-cache-warmup                   everyTicks(1)                            960       是
//	compensate-recharge-invoices        everyTicks(4)                           1800       是
//	service-runtime-sync（二期新增）     everyTicks(2)                            600       是
//
// `log-archive` 不允许人工触发是**旧系统刻意为之**：归档会读全表并写冷存储，
// 一次管理端点请求触发小时级 IO 会把 API 进程拖住（旧注释原文）。本包沿用。
//
// # 四个 automation 任务的实际周期由平台设置决定
//
// 旧系统从 `platform_settings`（group_key='automation'）读
// `*_schedule_mode` / `*_schedule_time`，缺省时用 `AutomationScheduleExpression`
// 的默认值。注册表里只放**默认值**；运行期取值由
// `Repository.AutomationSettings` 覆盖（见 service.go 的 resolveTrigger）。
//
// # 插件 / 旧 Hook / 上游任务
//
// 旧系统还有三个 Provider（插件清单、旧 Hook、上游供应商）。Go 侧没有
// 插件注册表、旧 Hook 扫描器与上游任务源，因此注册表里**一条都没有**。
// 把这些任务写死成常量会造出「永远失败」的幽灵任务——它们根本没有执行体。

import (
	"fmt"
	"strings"
)

// automationSettingsGroup 是平台设置里自动化配置的分组键。
const automationSettingsGroup = "automation"

// CoreTasks 是系统内置任务清单。
//
// 顺序即列表排序依据（契约未声明排序；按旧管理端的展示顺序给出，
// 让运营对照旧系统时不必重新找位置）。
//
// 这份切片是包级变量而不是函数返回值：注册表必须能被测试逐条断言
// （键唯一、租约合法、cron 可解析），函数返回值无法在包外检查。
// 它**不得**在运行期被修改——`NewService` 会深拷贝一份编译结果。
var CoreTasks = []TaskDefinition{
	{
		Key: "service-auto-renew", Name: "服务自动续费", Category: "服务续费",
		Description:  "扫描开启自动续费的服务，余额充足时自动创建续费账单并完成支付处理。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 4}},
		LeaseSeconds: 960, ManualTriggerable: true,
	},
	{
		Key: "referral-release-rewards", Name: "推荐奖励释放", Category: "推荐奖励",
		Description:  "把已过冻结期的推荐奖励转入可提现余额，并记录推荐账户流水。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 1}},
		LeaseSeconds: 1200, ManualTriggerable: true,
	},
	{
		Key: "service-lifecycle-maintenance", Name: "服务生命周期维护", Category: "服务生命周期",
		Description:  "处理服务到期暂停、暂停通知和到期后自动取消。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 1}},
		LeaseSeconds: 960, ManualTriggerable: true,
	},
	{
		Key: "billing-maintenance", Name: "账单自动化维护", Category: "账单提醒",
		Description:  "处理续费提醒、自动生成账单、账单到期提醒与逾期催付。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "0 * * * *"}},
		LeaseSeconds: 1800, ManualTriggerable: true,
	},
	{
		Key: "log-archive", Name: "日志归档", Category: "系统维护",
		Description: "每天归档超过保留期限的普通日志，并写入归档审计与执行报告。",
		Source:      SourceCore,
		Triggers:    []TriggerSpec{{Cron: "0 2 * * *"}},
		// 旧系统 manualTriggerable=false：归档是小时级 IO，不得由管理端点触发。
		LeaseSeconds: 3660, ManualTriggerable: false,
	},
	{
		Key: "log-capacity-guard", Name: "日志表容量护栏", Category: "系统维护",
		Description:  "只读检查高增长日志/审计表容量，超过阈值时告警。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 24}},
		LeaseSeconds: 180, ManualTriggerable: true,
	},
	{
		Key: "log-archive-health", Name: "日志归档健康与容量检查", Category: "系统维护",
		Description:  "只读检查日志归档候选积压、最近成功/失败批次与归档文件规模。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 4}},
		LeaseSeconds: 360, ManualTriggerable: true,
	},
	{
		Key: "mix-restore-replay", Name: "混合支付待回补重放", Category: "财务",
		Description:  "重放「预下单失败但预扣余额回收失败」的记录，把滞留在账上的预扣余额退回用户。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 1}},
		LeaseSeconds: 360, ManualTriggerable: true,
	},
	{
		Key: "finance-ledger-audit", Name: "财务流水一致性审计", Category: "财务",
		Description:  "每日只读审计财务台账：余额与流水合计是否一致、来源字段完整性、充值账单桥接覆盖。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "15 4 * * *"}},
		LeaseSeconds: 900, ManualTriggerable: true,
	},
	{
		Key: "finance-account-balance-reconcile", Name: "账户余额快照对账", Category: "财务",
		Description:  "每日只读核对财务流水最新 balance_after 快照与账户余额是否一致。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "45 4 * * *"}},
		LeaseSeconds: 420, ManualTriggerable: true,
	},
	{
		Key: "finance-payment-structure-audit", Name: "支付域结构缺陷巡检", Category: "财务",
		Description:  "每日只读巡检 payments 三元唯一键覆盖率、订单实收投影漂移与 order_id 冗余列一致性。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "0 5 * * *"}},
		LeaseSeconds: 420, ManualTriggerable: true,
	},
	{
		Key: "finance-hot-standby-drift", Name: "财务热备漂移对账", Category: "财务",
		Description:  "每日只读三方对账：账户余额、批次剩余合计与 user_accounts 热备列。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "15 5 * * *"}},
		LeaseSeconds: 420, ManualTriggerable: true,
	},
	{
		Key: "finance-operations-prune", Name: "财务幂等记录清理", Category: "财务",
		Description:  "每天清理超过保留期（默认 30 天）的财务幂等记录，防止 finance_operations 无限增长。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "30 4 * * *"}},
		LeaseSeconds: 420, ManualTriggerable: true,
	},
	{
		Key: "open-api-call-log-prune", Name: "开放 API 调用记录清理", Category: "系统维护",
		Description:  "每天清理超过保留期（默认 90 天）的开放 API 调用记录。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "45 3 * * *"}},
		LeaseSeconds: 420, ManualTriggerable: true,
	},
	{
		Key: "stale-record-prune", Name: "过期记录清理", Category: "系统维护",
		Description:  "每天清理过期即无价值的记录：过期/闲置令牌与超期失败任务（保留 30 天）。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "30 3 * * *"}},
		LeaseSeconds: 900, ManualTriggerable: true,
	},
	{
		Key: "ticket-auto-close", Name: "工单自动关闭", Category: "工单管理",
		Description:  "关闭超过阈值且长期无客户回复的工单。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{Cron: "0 * * * *"}},
		LeaseSeconds: 1200, ManualTriggerable: true,
	},
	{
		Key: "order-cleanup", Name: "账单与充值清理", Category: "账单清理",
		Description:  "自动取消超过 5 分钟未付款的订单、账单和充值单；并收敛关联账单已取消超 7 天的挂账订单。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 1}},
		LeaseSeconds: 960, ManualTriggerable: true,
	},
	{
		Key: "site-cache-warmup", Name: "首页缓存预热", Category: "站点缓存",
		Description:  "刷新首页与产品目录缓存，保持站点缓存热度。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 1}},
		LeaseSeconds: 960, ManualTriggerable: true,
	},
	{
		Key: "compensate-recharge-invoices", Name: "充值账单补偿", Category: "财务补偿",
		Description:  "扫描成功但缺失账单关联的充值支付记录，补建充值账单。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 4}},
		LeaseSeconds: 1800, ManualTriggerable: true,
	},
	{
		// 二期新增（旧系统无对应）：开通成功后周期刷新上游运行态快照，
		// 为 /client/services/{id}/metrics、/connection、/module_status 供数。
		Key: "service-runtime-sync", Name: "服务运行态同步", Category: "服务生命周期",
		Description:  "周期刷新已开通服务的上游运行态快照；单服务失败不阻断整批，失败时不覆盖 synced_at。",
		Source:       SourceCore,
		Triggers:     []TriggerSpec{{EveryTicks: 2}},
		LeaseSeconds: 600, ManualTriggerable: true,
	},
}

// automationModeDefaults 是四个可配置任务的**默认**周期（旧
// `AutomationScheduleExpression` 的默认值）。
//
// key 是平台设置里的 item_key 前缀，值是该任务的默认模式与默认时刻。
// 时刻只对 hourly / daily 有意义；every_fifteen/thirty 由槽位决定。
var automationModeDefaults = map[string]struct {
	mode string
	time string
}{
	"service_lifecycle_schedule":   {mode: "every_fifteen_minutes", time: "00:00:00"},
	"billing_maintenance_schedule": {mode: "hourly", time: "00:00:00"},
	"ticket_auto_close_schedule":   {mode: "hourly", time: "00:00:00"},
	"order_cleanup_schedule":       {mode: "every_fifteen_minutes", time: "00:00:00"},
}

// automationSettingPrefixByTask 把任务键映射到「设置项前缀」。
//
// 只有这四个任务受平台设置影响；其余任务（cron 固定或心跳固定）不受配置驱动。
var automationSettingPrefixByTask = map[string]string{
	"service-lifecycle-maintenance": "service_lifecycle_schedule",
	"billing-maintenance":           "billing_maintenance_schedule",
	"ticket-auto-close":             "ticket_auto_close_schedule",
	"order-cleanup":                 "order_cleanup_schedule",
}

// 自动化模式的闭集（旧 `AutomationScheduleExpression::modes`）。
const (
	modeEveryFifteenMinutes = "every_fifteen_minutes"
	modeEveryThirtyMinutes  = "every_thirty_minutes"
	modeHourly              = "hourly"
	modeDaily               = "daily"
)

// registryErrf 构造注册表自检错误。
//
// 它是**装配期**错误（不是给客户端的 422）：返回普通 error，由 NewService
// 包成 PLT_INTERNAL 并让启动失败。
func registryErrf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

// validateRegistry 校验注册表自身是否自洽。
//
// 这是注册表的**唯一一道防线**：注册表是常量，写错不会在编译期暴露，
// 而在运行期表现为「某个任务永远没有下次」或「触发时 404」。
// 因此 `NewService` 每次构造都跑一遍（20 条，成本可忽略）。
func validateRegistry(defs []TaskDefinition) error {
	if len(defs) == 0 {
		return registryErrf("注册表不能为空")
	}
	seen := make(map[string]struct{}, len(defs))
	for i := range defs {
		d := &defs[i]
		key := strings.TrimSpace(d.Key)
		if key == "" || key != d.Key {
			return registryErrf("第 %d 条任务的 key 不能为空且不能含首尾空白", i)
		}
		if len(key) > maxTaskKeyLen {
			return registryErrf("任务 %q 的 key 超过 %d 字节（台账列宽）", key, maxTaskKeyLen)
		}
		if _, dup := seen[key]; dup {
			return registryErrf("任务 key 重复: %q", key)
		}
		seen[key] = struct{}{}
		if strings.TrimSpace(d.Name) == "" {
			return registryErrf("任务 %q 的 name 不能为空", key)
		}
		if !d.Source.Valid() {
			return registryErrf("任务 %q 的来源 %q 不在闭集内", key, string(d.Source))
		}
		if len(d.Triggers) == 0 {
			return registryErrf("任务 %q 至少需要一条触发器", key)
		}
		for _, tr := range d.Triggers {
			if err := validateTriggerSpec(tr); err != nil {
				return registryErrf("任务 %q 的触发器非法: %v", key, err)
			}
		}
		if d.LeaseSeconds < minLeaseSeconds {
			return registryErrf("任务 %q 的租约 %d 秒低于下限 %d 秒", key, d.LeaseSeconds, minLeaseSeconds)
		}
	}
	return nil
}

// validateTriggerSpec 校验一条触发器声明。
func validateTriggerSpec(tr TriggerSpec) error {
	switch {
	case tr.Cron != "" && tr.EveryTicks != 0:
		return fmt.Errorf("cron 与 every_ticks 只能二选一")
	case tr.Cron != "":
		if _, err := parseCron(tr.Cron); err != nil {
			return err
		}
		return nil
	case tr.EveryTicks > 0:
		if tr.EveryTicks > maxEveryTicks {
			return fmt.Errorf("every_ticks %d 超过上限 %d", tr.EveryTicks, maxEveryTicks)
		}
		if tr.Offset < 0 || tr.Offset >= tr.EveryTicks {
			return fmt.Errorf("offset %d 必须在 0..%d 之间", tr.Offset, tr.EveryTicks-1)
		}
		return nil
	default:
		return fmt.Errorf("触发器必须有 cron 或 every_ticks")
	}
}
