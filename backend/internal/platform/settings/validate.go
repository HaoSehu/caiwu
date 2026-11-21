package settings

// 本文件是「按分组校验 + 生成视图」的纯函数集，与 HTTP 层解耦。
//
// # 为什么校验要在服务端做（旧系统也是）
//
// 前端已经有同样的范围与格式校验（`pages/settings/index.vue` 的
// `validateSettings`），但它挡不住脚本、旧版前端与直接调 API 的集成。
// 而这些值会喂给自动化任务：
//
//   - `*_schedule_mode` 只允许四个闭集值，`*_schedule_time` 必须是
//     「分钟为 00/15/30/45、秒为 00」——不合法的组合会让心跳任务**永不触发**
//     （cron 表达式由这两个值拼出来），表现为「自动化突然不跑了」；
//   - `log_archive` 的 `pt_archiver_binary` / `pt_archiver_defaults_file`
//     会被拼进运维命令，必须是绝对路径且不含 `..`；
//   - 数值范围（保留天数、并发数、批量大小）直接决定磁盘占用与对主库的压。
//
// 因此这里的校验与旧系统 `SettingService::validateAutomationScheduleSettings` /
// `validateLogArchiveSettings` **逐条对齐**，只是错误载荷换成 RFC 9457 的
// 字段级用法。

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ─────────────────────────────────────────────────────────────
// automation 组
// ─────────────────────────────────────────────────────────────

// scheduleModes 是调度周期的闭集（与旧系统 AutomationScheduleExpression::modes 一致）。
var scheduleModes = map[string]struct{}{
	"every_fifteen_minutes": {},
	"every_thirty_minutes":  {},
	"hourly":                {},
	"daily":                 {},
}

// hourlyAligned 是「小时/每天」两种周期允许的执行时刻格式。
//
// 分钟必须是 00/15/30/45、秒必须是 00：心跳任务本身就是每 15 分钟一跳，
// 写 `00:05:00` 的任务永远不会在心跳点被触发。
var hourlyAligned = regexp.MustCompile(`^([01]\d|2[0-3]):(00|15|30|45):00$`)

// automationSchedulePairs 是「周期键 + 时间键」的配对（前缀 → 中文名）。
//
// 四个前缀与 `automationDefaults` 的键一一对应；漏一个就意味着那组任务
// 可以存进非法值。顺序固定，保证同一份入参永远得到同一条错误。
var automationSchedulePairs = []struct{ prefix, label string }{
	{"service_lifecycle", "服务生命周期"},
	{"billing_maintenance", "账单自动化"},
	{"ticket_auto_close", "工单自动关闭"},
	{"order_cleanup", "账单与充值清理"},
}

// validateAutomation 校验 automation 组。
//
// current 是该组**当前生效值**（库里已有值覆盖默认值）；校验时按
// 「入参优先，否则当前值」解析，因为周期与时间是一对：只改周期不改时间时，
// 也要能用当前时间验证新周期是否合法（旧系统同款语义）。
func validateAutomation(values, current map[string]string) error {
	resolve := func(key string) string {
		if v, ok := values[key]; ok {
			return strings.TrimSpace(v)
		}
		if v, ok := current[key]; ok {
			return strings.TrimSpace(v)
		}
		return automationDefaults[key]
	}

	for _, p := range automationSchedulePairs {
		modeKey := p.prefix + "_schedule_mode"
		timeKey := p.prefix + "_schedule_time"

		mode := resolve(modeKey)
		if _, ok := scheduleModes[mode]; !ok {
			return errInvalid(modeKey,
				fmt.Sprintf("%s的执行周期不受支持（可选：every_fifteen_minutes / every_thirty_minutes / hourly / daily）", p.label))
		}
		if mode == "hourly" || mode == "daily" {
			if !hourlyAligned.MatchString(resolve(timeKey)) {
				return errInvalid(timeKey,
					fmt.Sprintf("%s的执行时间仅支持分钟为 00、15、30 或 45，且秒必须为 00", p.label))
			}
		}
	}

	// 整数字段范围（旧系统 getAutomationConfig 的 min/max）。
	intRules := map[string]struct {
		label string
		min   int
		max   int
	}{
		"expire_suspend_after_days":           {"到期后暂停天数", 0, 365},
		"expire_terminate_after_days":         {"暂停后终止天数", 1, 365},
		"invoice_unpaid_before_due_days":      {"未支付账单到期前提醒天数", 0, 30},
		"invoice_unpaid_second_reminder_days": {"未支付账单第二次提醒天数", 0, 30},
		"ticket_auto_close_after_hours":       {"工单自动关闭时长（小时）", 1, 720},
	}
	for key, rule := range intRules {
		raw, present := values[key]
		if !present {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n < rule.min || n > rule.max {
			return errInvalid(key, fmt.Sprintf("%s必须在 %d 到 %d 之间", rule.label, rule.min, rule.max))
		}
	}

	// 逾期提醒天数：逗号分隔的非负整数列表。
	if raw, present := values["invoice_overdue_reminder_days"]; present {
		if err := validateIntegerList(raw, 0, 365); err != nil {
			return errInvalid("invoice_overdue_reminder_days", "逾期提醒天数必须是逗号分隔的非负整数（如 1,3,5），每项 0 到 365")
		}
	}
	return nil
}

// validateIntegerList 校验逗号分隔的整数列表（每项在 [min,max]）。
func validateIntegerList(raw string, lo, hi int) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("空列表")
	}
	for _, part := range strings.Split(trimmed, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < lo || n > hi {
			return fmt.Errorf("非法整数项")
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// log_archive 组
// ─────────────────────────────────────────────────────────────

// logArchiveKeys 是 `log_archive` 组允许写入的键闭集（旧系统同名常量）。
var logArchiveKeys = map[string]struct{}{
	"retention_days":            {},
	"file_retention_days":       {},
	"pt_archiver_binary":        {},
	"pt_archiver_defaults_file": {},
	"concurrency":               {},
	"batch_size":                {},
	"sleep_seconds":             {},
}

// logArchiveIntRules 是 `log_archive` 的整数字段范围。
var logArchiveIntRules = map[string]struct {
	label string
	min   int
	max   int
}{
	"retention_days":      {"日志保留天数", 1, 3650},
	"file_retention_days": {"归档文件保留天数", 1, 3650},
	"concurrency":         {"并发数", 1, 8},
	"batch_size":          {"批量大小", 100, 10000},
	"sleep_seconds":       {"批次间隔（秒）", 0, 60},
}

// validateLogArchive 校验 log_archive 组。
//
// 与旧系统一致：**键必须全在闭集内**（多一个键就整体拒绝），
// 路径必须绝对且不含 `..`，整数必须在范围内。
// 键闭集为什么这么严：这组的键会被拼进运维命令（pt-archiver 参数），
// 任意键名进了这组就意味着「有人以为它能生效」，而实际上没有任何代码读它。
func validateLogArchive(values, current map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	for key := range values {
		if _, ok := logArchiveKeys[key]; !ok {
			return errInvalid("values", fmt.Sprintf("日志归档配置包含不受支持的字段：%s", key))
		}
	}

	resolve := func(key string) string {
		if v, ok := values[key]; ok {
			return strings.TrimSpace(v)
		}
		if v, ok := current[key]; ok {
			return strings.TrimSpace(v)
		}
		for _, d := range groupDefaults[GroupLogArchive] {
			if d.Key == key {
				return d.Value
			}
		}
		return ""
	}

	pathRules := []struct{ key, label string }{
		{"pt_archiver_binary", "pt-archiver 可执行文件"},
		{"pt_archiver_defaults_file", "pt-archiver 配置文件"},
	}
	for _, r := range pathRules {
		if !isAbsolutePathWithoutParentTraversal(resolve(r.key)) {
			return errInvalid(r.key, fmt.Sprintf("%s必须为不含 .. 的绝对路径", r.label))
		}
	}

	for key, rule := range logArchiveIntRules {
		raw := resolve(key)
		n, err := strconv.Atoi(raw)
		if err != nil || n < rule.min || n > rule.max {
			return errInvalid(key, fmt.Sprintf("%s必须在 %d 到 %d 之间", rule.label, rule.min, rule.max))
		}
	}
	return nil
}

// isAbsolutePathWithoutParentTraversal 报告路径是否为不含 `..` 的绝对路径。
//
// 同时接受 POSIX 与 Windows 形态（`/usr/bin/x` 与 `C:\tools\x`）：
// 部署在 Windows 上的开发/预发环境同样要能配置，而判据的实质只有两条
// ——「是绝对路径」与「没有上跳」。`..` 的检查放在 `filepath.Clean` 之前，
// 是为了拦住 `a/../..` 这类清洗后才暴露上跳的写法。
func isAbsolutePathWithoutParentTraversal(path string) bool {
	if path == "" {
		return false
	}
	if strings.Contains(path, "..") {
		return false
	}
	// POSIX 绝对路径
	if strings.HasPrefix(path, "/") {
		return true
	}
	// Windows 盘符绝对路径：`C:\` 或 `C:/`
	if len(path) >= 3 && isASCIILetter(path[0]) && path[1] == ':' &&
		(path[2] == '\\' || path[2] == '/') {
		return true
	}
	return false
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ─────────────────────────────────────────────────────────────
// 分组分发
// ─────────────────────────────────────────────────────────────

// validateGroupValues 按分组执行附加校验。
//
// 只有 `automation` 与 `log_archive` 有附加规则；其余分组不做字段级校验
// ——它们的键是自由配置（站点名称、奖励比例等），语义校验在前端与消费方。
// **不为其余分组编造闭集**：闭集一旦与服务端实际读的键不一致，
// 就会出现「配置存不进去」或「存进去没人读」两种静默失效。
func validateGroupValues(group string, values, current map[string]string) error {
	switch group {
	case GroupAutomation:
		return validateAutomation(values, current)
	case GroupLogArchive:
		return validateLogArchive(values, current)
	default:
		return nil
	}
}

// ─────────────────────────────────────────────────────────────
// 视图
// ─────────────────────────────────────────────────────────────

// maskPreview 是敏感项的唯一预览形态。
const maskPreview = "******"

// buildItem 把一行（或默认值）转成对外条目。
//
// 三条硬约束：
//   - 敏感项的 `Value` 恒为 nil：即使库里存的是明文（历史脏数据），
//     也不回显；`secret: true` 告诉前端「这里是敏感项」；
//   - `Configured` 只看「库里有没有非空值」——敏感项不解密也能回答；
//   - `ValuePreview` 对非敏感项回原文（前端把它当展示值）。
func buildItem(key, value string, exists, secret bool) Item {
	item := Item{
		Key:        key,
		Secret:     secret,
		Configured: exists && !IsEmptyValue(value),
	}
	if secret {
		item.Value = nil
		if item.Configured {
			preview := maskPreview
			item.ValuePreview = &preview
		} else {
			empty := ""
			item.ValuePreview = &empty
		}
		return item
	}
	item.Value = value
	preview := value
	item.ValuePreview = &preview
	return item
}

// BuildGroupView 把「库里的行」与「分组默认值」合成契约的 SettingGroup。
//
// 合成规则（与旧系统 `getGroupSettings` 对齐）：
//   - 默认项先出，库里同名的行覆盖默认值；
//   - 库里有、默认值没有的键追加在后（按查询顺序 = item_key 升序）；
//   - 插件接管的键与通知模板正文键**一律不展示**——它们由插件/模板服务维护，
//     在设置页里展示会让人以为改得动。
func BuildGroupView(group string, rows []Row) GroupView {
	stored := make(map[string]Row, len(rows))
	order := make([]string, 0, len(rows))
	for _, r := range rows {
		if IsPluginSettingKey(group, r.Key) || IsNotificationTemplateSettingKey(group, r.Key) {
			continue
		}
		stored[r.Key] = r
		order = append(order, r.Key)
	}

	defaults := groupDefaults[group]
	items := make([]Item, 0, len(defaults)+len(order))
	seen := make(map[string]struct{}, len(defaults)+len(order))

	for _, d := range defaults {
		value := d.Value
		exists := false
		if r, ok := stored[d.Key]; ok {
			value = r.Value
			exists = r.Exists
		}
		items = append(items, buildItem(d.Key, value, exists, IsSensitiveKey(d.Key)))
		seen[d.Key] = struct{}{}
	}

	for _, key := range order {
		if _, done := seen[key]; done {
			continue
		}
		r := stored[key]
		items = append(items, buildItem(r.Key, r.Value, r.Exists, IsSensitiveKey(r.Key)))
		seen[key] = struct{}{}
	}

	return GroupView{Group: group, Items: items}
}

// mergeCurrent 把「默认值 + 库里值」合成校验用的当前值表。
func mergeCurrent(group string, rows []Row) map[string]string {
	out := make(map[string]string, len(rows)+len(automationDefaults))
	if group == GroupAutomation {
		for k, v := range automationDefaults {
			out[k] = v
		}
	}
	for _, r := range rows {
		out[r.Key] = r.Value
	}
	return out
}
